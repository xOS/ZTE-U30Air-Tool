package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/sms"
)

type deletePreview struct {
	token     string
	expires   time.Time
	selection string
	ids       []string
	external  []sms.Position
}

const defaultSMSDB = "/data/user/0/com.android.providers.telephony/databases/mmssms.db"

const deletableSMS = "type IN (1,2) AND read=1 AND coalesce(locked,0)=0"

func randomToken() (string, error) {
	var data [24]byte
	_, err := rand.Read(data[:])
	return hex.EncodeToString(data[:]), err
}

func makeDeletePreview(db sms.DB, search string) (deletePreview, error) {
	filter, err := sms.SearchCondition(search)
	if err != nil {
		return deletePreview{}, err
	}
	data, err := db.Query("SELECT date,_id,type,coalesce(hex(address),''),coalesce(hex(body),'') FROM sms WHERE " + deletableSMS + filter + " AND date>=0 ORDER BY date,_id LIMIT 200;")
	if err != nil {
		return deletePreview{}, err
	}
	if data == "" {
		return deletePreview{}, nil
	}
	var terms, ids []string
	total := 0
	for _, row := range strings.Split(data, "\n") {
		cols := strings.Split(row, "|")
		if len(cols) != 5 {
			return deletePreview{}, fmt.Errorf("短信快照格式有误")
		}
		pos, err := sms.ParsePosition(cols[0], cols[1])
		if err != nil || (cols[2] != "1" && cols[2] != "2") {
			return deletePreview{}, fmt.Errorf("短信标识有误")
		}
		if _, err := hex.DecodeString(cols[3]); err != nil {
			return deletePreview{}, fmt.Errorf("短信号码编码有误")
		}
		if _, err := hex.DecodeString(cols[4]); err != nil {
			return deletePreview{}, fmt.Errorf("短信内容编码有误")
		}
		term := fmt.Sprintf("(_id=%d AND date=%d AND type=%s AND coalesce(hex(address),'')='%s' AND coalesce(hex(body),'')='%s')",
			pos.ID, pos.Date, cols[2], cols[3], cols[4])
		if len(term) > 40000 {
			continue
		}
		if total+len(term)+4 > 45000 {
			break
		}
		terms = append(terms, term)
		ids = append(ids, strconv.FormatInt(pos.ID, 10))
		total += len(term) + 4
	}
	if len(ids) == 0 {
		return deletePreview{}, nil
	}
	token, err := randomToken()
	if err != nil {
		return deletePreview{}, err
	}
	return deletePreview{token: token, expires: time.Now().Add(2 * time.Minute), selection: deletableSMS + " AND (" + strings.Join(terms, " OR ") + ")", ids: ids}, nil
}

func (u *webUI) previewDelete(search ...string) (object, error) {
	term, source := "", ""
	if len(search) > 0 {
		term = search[0]
	}
	if len(search) > 1 {
		source = search[1]
	}
	var preview deletePreview
	var err error
	if source != "external" {
		preview, err = makeDeletePreview(u.app.db, term)
		if err != nil {
			return nil, err
		}
	}
	if source != "internal" {
		device := ""
		if len(search) > 2 {
			device = u.externalFilterDevice(search[2])
		}
		_ = u.externalState(func(s *externalCommunicationsState) bool {
			for _, row := range s.Messages {
				if len(preview.ids)+len(preview.external) >= 200 {
					break
				}
				if row.Read && (device == "" || device == row.Device) && externalSMSMatches(row, "", term) {
					preview.external = append(preview.external, row.Position)
				}
			}
			return false
		})
	}
	if preview.token == "" && len(preview.external) > 0 {
		preview.token, err = randomToken()
		if err != nil {
			return nil, err
		}
		preview.expires = time.Now().Add(2 * time.Minute)
	}
	u.mu.Lock()
	u.deletePreview = preview
	u.mu.Unlock()
	count := len(preview.ids) + len(preview.external)
	return object{"token": preview.token, "count": count, "total": count}, nil
}

func (u *webUI) deleteMessage(ctx context.Context, pos sms.Position, password string) (object, error) {
	if u.command == nil && u.app.db.Path != defaultSMSDB {
		return nil, fmt.Errorf("只允许对原厂短信库执行删除")
	}
	u.smsReadMu.Lock()
	defer u.smsReadMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	db := u.app.db
	match := fmt.Sprintf("_id=%d AND date=%d AND type IN (1,2,3,4,5,6)", pos.ID, pos.Date)
	locked, err := db.Query("SELECT coalesce(locked,0) FROM sms WHERE " + match + ";")
	if err != nil {
		return nil, err
	}
	if locked != "0" {
		return nil, fmt.Errorf("该短信已锁定或已移除，请刷新列表")
	}
	if err := u.deleteSelectedMessages(ctx, match+" AND coalesce(locked,0)=0", password); err != nil {
		return nil, fmt.Errorf("Android 短信提供程序拒绝删除")
	}
	if !zteWait(ctx, 6*time.Second, func(context.Context) bool {
		left, err := db.Query("SELECT COUNT(*) FROM sms WHERE " + match + ";")
		return err == nil && left == "0"
	}) {
		return nil, fmt.Errorf("未能确认短信已删除")
	}
	result := object{"deleted": 1}
	if unread, err := db.UnreadCount(); err == nil {
		result["unread"] = unread
	}
	return result, nil
}

func (u *webUI) deleteSelectedMessages(ctx context.Context, selection, password string) error {
	if u.stock.zte != nil && password != "" {
		rows, err := u.app.db.Query("SELECT _id FROM sms WHERE " + selection + " ORDER BY _id;")
		if err != nil {
			return err
		}
		return u.stock.zte.deleteSMS(ctx, password, rows)
	}
	_, err := u.runner()(ctx, "/system/bin/content", "delete", "--uri", "content://sms", "--user", "0", "--where", selection)
	return err
}

func (u *webUI) deleteRead(ctx context.Context, token string, password ...string) (object, error) {
	if u.command == nil && u.app.db.Path != defaultSMSDB {
		return nil, fmt.Errorf("只允许对 设备的原厂短信库执行确认删除")
	}
	u.mu.Lock()
	preview := u.deletePreview
	if token != "" && token == preview.token {
		u.deletePreview = deletePreview{}
	}
	u.mu.Unlock()
	if token == "" || token != preview.token || time.Now().After(preview.expires) || (preview.selection == "" && len(preview.external) == 0) {
		return nil, fmt.Errorf("预览已过期，请重新检查已读短信")
	}
	u.smsReadMu.Lock()
	defer u.smsReadMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if preview.selection == "" {
		n, err := u.deleteExternalSnapshot(preview.external)
		return object{"deleted": n, "changed": n}, err
	}
	count, err := u.app.db.Query("SELECT COUNT(*) FROM sms WHERE " + preview.selection + ";")
	if err != nil {
		return nil, err
	}
	if count == "0" {
		n, err := u.deleteExternalSnapshot(preview.external)
		return object{"deleted": n, "changed": n}, err
	}
	credential := ""
	if len(password) != 0 {
		credential = password[0]
	}
	err = u.deleteSelectedMessages(ctx, preview.selection, credential)
	if err != nil {
		return nil, fmt.Errorf("Android 短信提供程序拒绝删除")
	}
	query := "SELECT COUNT(*) FROM sms WHERE _id IN (" + strings.Join(preview.ids, ",") + ");"
	var left string
	zteWait(ctx, 6*time.Second, func(context.Context) bool {
		left, err = u.app.db.Query(query)
		return err == nil && left == "0"
	})
	if err != nil {
		return nil, fmt.Errorf("无法复核删除结果")
	}
	number, err := strconv.Atoi(left)
	if err != nil {
		return nil, fmt.Errorf("无法复核删除结果")
	}
	n, err := u.deleteExternalSnapshot(preview.external)
	deleted := max(0, len(preview.ids)-number) + n
	return object{"deleted": deleted, "changed": deleted}, err
}

type commandFunc func(context.Context, string, ...string) ([]byte, error)

func systemCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}
