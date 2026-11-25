package app

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/sms"
)

const unreadInbox = "type=1 AND read=0"

func (u *webUI) setInboxRead(ctx context.Context, selection string) error {
	if u.command == nil && u.app.db.Path != defaultSMSDB {
		return fmt.Errorf("只允许对 设备的原厂短信库执行已读操作")
	}
	// SQLite applies the read and conversation-counter triggers in one transaction.
	db := u.app.db
	if u.stock.zte != nil {
		return sms.SetInboxFlags(ctx, db.Path, selection, true)
	}
	if db.Tool == "" {
		return sms.MarkInboxRead(ctx, db.Path, selection)
	}
	target := (&url.URL{Scheme: "file", Path: db.Path, RawQuery: "mode=rw"}).String()
	_, err := u.runner()(ctx, db.Tool, "-batch", "-bail", "-init", "/dev/null",
		"-cmd", ".timeout 1500", target, "UPDATE sms SET read=1,seen=1 WHERE "+unreadInbox+" AND "+selection+";")
	return err
}

func (u *webUI) markMessageRead(ctx context.Context, pos sms.Position) (object, error) {
	u.smsReadMu.Lock()
	defer u.smsReadMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	selection := fmt.Sprintf("_id=%d AND date=%d", pos.ID, pos.Date)
	query := "SELECT read FROM sms WHERE type=1 AND " + selection + ";"
	before, err := u.app.db.Query(query)
	if err != nil {
		return nil, err
	}
	if before != "0" && before != "1" {
		return nil, fmt.Errorf("找不到这条收件箱短信，请刷新列表")
	}
	changed := 0
	if before == "0" {
		updateErr := u.setInboxRead(ctx, selection)
		after, queryErr := u.app.db.Query("SELECT read,seen FROM sms WHERE type=1 AND " + selection + ";")
		if queryErr != nil {
			return nil, fmt.Errorf("无法复核短信已读状态")
		}
		if after != "1|1" {
			if updateErr != nil {
				return nil, fmt.Errorf("未能写入短信库，请重试")
			}
			return nil, fmt.Errorf("短信已读状态未更新，请重试")
		}
		changed = 1
	}
	result := object{"read": true, "changed": changed}
	if unread, err := u.app.db.UnreadCount(); err == nil {
		result["unread"] = unread
	}
	return result, nil
}

func (u *webUI) markMessageUnread(ctx context.Context, pos sms.Position) (object, error) {
	if u.command == nil && u.app.db.Path != defaultSMSDB {
		return nil, fmt.Errorf("只允许对原厂短信库执行未读标记")
	}
	u.smsReadMu.Lock()
	defer u.smsReadMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	match := fmt.Sprintf("type=1 AND _id=%d AND date=%d", pos.ID, pos.Date)
	db := u.app.db
	query := "SELECT read,seen FROM sms WHERE " + match + ";"
	before, err := db.Query(query)
	if err != nil || before == "" {
		return nil, fmt.Errorf("找不到这条收件箱短信，请刷新列表")
	}
	changed := 0
	if before != "0|0" {
		if err := sms.SetInboxFlags(ctx, db.Path, match, false); err != nil {
			return nil, fmt.Errorf("未能更新短信及会话的未读状态")
		}
		value, err := db.Query(query)
		if err != nil || value != "0|0" {
			return nil, fmt.Errorf("未读标记未通过回读")
		}
		changed = 1
	}
	result := object{"read": false, "changed": changed}
	if unread, err := db.UnreadCount(); err == nil {
		result["unread"] = unread
	}
	return result, nil
}

func (u *webUI) markInboxRead(ctx context.Context) (object, error) {
	return u.markMatchingInboxRead(ctx, "")
}

func (u *webUI) markMatchingInboxRead(ctx context.Context, search string) (object, error) {
	if u.command == nil && u.app.db.Path != defaultSMSDB {
		return nil, fmt.Errorf("只允许对 设备的原厂短信库执行已读操作")
	}
	u.smsReadMu.Lock()
	defer u.smsReadMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	filter, err := sms.SearchCondition(search)
	if err != nil {
		return nil, err
	}
	rows, err := u.app.db.Query("SELECT _id,coalesce(date,-1) FROM sms WHERE " + unreadInbox + filter + " ORDER BY _id LIMIT 5000;")
	if err != nil {
		return nil, err
	}
	var ids []string
	for row := range strings.SplitSeq(rows, "\n") {
		if row == "" {
			continue
		}
		idText, dateText, _ := strings.Cut(row, "|")
		id, idErr := strconv.ParseInt(idText, 10, 64)
		date, dateErr := strconv.ParseInt(dateText, 10, 64)
		if idErr != nil || dateErr != nil {
			return nil, fmt.Errorf("短信标识有误")
		}
		ids = append(ids, fmt.Sprintf("(%d,%d)", id, date))
	}

	result := object{}
	changed := 0
	for batch := range slices.Chunk(ids, 1000) {
		// Match the snapshot so newly arrived SMS stay unread and do not affect the count.
		match := "(_id,coalesce(date,-1)) IN (VALUES " + strings.Join(batch, ",") + ")"
		updateErr := u.setInboxRead(ctx, match)
		value, queryErr := u.app.db.Query("SELECT COUNT(*) FROM sms WHERE type=1 AND read=1 AND seen=1 AND " + match + ";")
		count, countErr := strconv.Atoi(value)
		if queryErr != nil || countErr != nil {
			return nil, fmt.Errorf("无法复核已读结果")
		}
		changed += count
		if updateErr != nil || count != len(batch) {
			result["code"] = 400
			result["error"] = fmt.Sprintf("已将 %d 条短信标为已读，其余操作未完成", changed)
			break
		}
	}
	// The original WebUI reads changed for the completion message.
	result["changed"], result["marked"], result["updated"], result["count"] = changed, changed, changed, changed
	return result, nil
}
