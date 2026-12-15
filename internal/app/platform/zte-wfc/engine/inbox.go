// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	ims "github.com/damonto/ims-go"
	"github.com/damonto/ims-go/ims/sms"
	"github.com/ncruces/go-sqlite3"
	_ "github.com/ncruces/go-sqlite3/driver"
	"github.com/tetratelabs/wazero"
	pdu "github.com/warthog618/sms"
	"github.com/warthog618/sms/encoding/tpdu"
)

//go:embed sqlite3-fts3.wasm
var sqliteFTS3 []byte

func init() {
	sqlite3.Binary = sqliteFTS3
	sqlite3.RuntimeConfig = wazero.NewRuntimeConfigInterpreter().WithMemoryLimitPages(512)
}

const androidSMSDatabase = "/data/user/0/com.android.providers.telephony/databases/mmssms.db"

type storedSMS struct {
	ID           string `json:"id"`
	Address      string `json:"address"`
	Body         string `json:"body"`
	Subscription int    `json:"subscription"`
	Date         int64  `json:"date"`
	Arrived      int64  `json:"arrived,omitempty"`
	Sent         bool   `json:"sent,omitempty"`
	Report       bool   `json:"report,omitempty"`
	Status       int    `json:"status"`
	RunID        int64  `json:"runId,omitempty"`
	Attempt      uint64 `json:"attempt,omitempty"`
}

type smsStore struct {
	subscription int
	card         *platformSIM
	native       *sql.DB
	directory    string
	mu           sync.Mutex
	runID        int64
	attempt      func() uint64
	emit         func(event)
	wake         chan struct{}
}

type multipart struct {
	Parts   [][]byte
	Created time.Time
}

type deliveryTracking struct {
	ID, Recipient, Submission string
	Created                   time.Time
	References                []int
	Delivered                 map[int]bool
	RunID                     int64
	Attempt                   uint64
}

func (s *smsStore) track(id, number string, submission ims.SMSSubmission, attempt uint64) {
	refs := make([]int, 0, len(submission.Segments))
	for _, segment := range submission.Segments {
		refs = append(refs, int(segment.TPReference))
	}
	value := deliveryTracking{ID: id, Recipient: number, Submission: submission.ID,
		Created: time.Now(), References: refs, Delivered: make(map[int]bool), RunID: s.runID, Attempt: attempt}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = saveRecord(filepath.Join(s.directory, "tracking-"+id+".json"), value)
}

func (s *smsStore) report(report ims.SMSReport) {
	if !report.Status.Delivered() && !report.Status.Failed() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	files, err := os.ReadDir(s.directory)
	if err != nil {
		return
	}
	var matched deliveryTracking
	var source string
	ref := int(report.MessageReference)
	for _, file := range files {
		if !strings.HasPrefix(file.Name(), "tracking-") || file.IsDir() {
			continue
		}
		path := filepath.Join(s.directory, file.Name())
		raw, err := os.ReadFile(path)
		var tracking deliveryTracking
		if err != nil || json.Unmarshal(raw, &tracking) != nil || !requestID.MatchString(tracking.ID) {
			continue
		}
		if time.Since(tracking.Created) > 7*24*time.Hour {
			_ = os.Remove(path)
			continue
		}
		if strings.TrimPrefix(tracking.Recipient, "+") != strings.TrimPrefix(report.Recipient, "+") || !containsReference(tracking.References, ref) ||
			report.SubmissionID != "" && tracking.Submission != report.SubmissionID {
			continue
		}
		if source != "" {
			return
		}
		source, matched = path, tracking
	}
	if source == "" || matched.Delivered == nil {
		return
	}
	status := 64
	if report.Status.Delivered() {
		matched.Delivered[ref] = true
		if len(matched.Delivered) < len(matched.References) {
			_ = saveRecord(source, matched)
			return
		}
		status = 0
	}
	record := storedSMS{ID: matched.ID, Subscription: s.subscription, Sent: true, Report: true, Status: status}
	if saveRecord(filepath.Join(s.directory, "report-"+matched.ID+".json"), record) == nil {
		_ = os.Remove(source)
		s.signalFlush()
		if s.emit != nil && matched.RunID == s.runID {
			state := "failed"
			if status == 0 {
				state = "delivered"
			}
			s.emit(event{Kind: "delivery", ID: matched.ID, State: state, Attempt: matched.Attempt})
		}
	}
}

func containsReference(refs []int, ref int) bool {
	for _, item := range refs {
		if item == ref {
			return true
		}
	}
	return false
}

func (s *smsStore) receive(ctx context.Context, message sms.Incoming) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.accept(ctx, message); err != nil {
		return &sms.RPError{Cause: sms.RPCauseMemoryCapacityExceeded}
	}
	return nil
}

func (s *smsStore) accept(ctx context.Context, message sms.Incoming) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(message.RawTPDU) == 0 || len(message.RawTPDU) > 256 || message.From == "" {
		return errors.New("invalid received SMS")
	}
	first, err := pdu.Unmarshal(message.RawTPDU)
	if err != nil {
		return err
	}
	parts := [][]byte{message.RawTPDU}
	text := message.Text
	fragments := ""
	if count, position, ref, combined := first.ConcatInfo(); combined && count > 1 {
		if count > 255 || position < 1 || position > count {
			return errors.New("invalid SMS concatenation header")
		}
		key := fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%d", message.From, ref, count)))
		path := filepath.Join(s.directory, "parts-"+key+".json")
		now := time.Now()
		group := multipart{Parts: make([][]byte, count), Created: now}
		if raw, err := os.ReadFile(path); err == nil {
			if json.Unmarshal(raw, &group) != nil || len(group.Parts) != count {
				return errors.New("invalid stored SMS fragments")
			}
			if now.Sub(group.Created) > 48*time.Hour {
				group = multipart{Parts: make([][]byte, count), Created: now}
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if previous := group.Parts[position-1]; len(previous) != 0 && !bytes.Equal(previous, message.RawTPDU) {
			return errors.New("conflicting SMS fragment")
		}
		group.Parts[position-1] = message.RawTPDU
		if err := saveRecord(path, group); err != nil {
			return err
		}
		decoded := make([]*tpdu.TPDU, count)
		for i, part := range group.Parts {
			if len(part) == 0 {
				return nil
			}
			decoded[i], err = pdu.Unmarshal(part)
			if err != nil {
				return err
			}
		}
		full, err := pdu.Decode(decoded)
		if err != nil {
			return err
		}
		parts, first, text = group.Parts, decoded[0], string(full)
		fragments = path
	}
	digest := sha256.New()
	for _, part := range parts {
		_, _ = digest.Write([]byte{byte(len(part) >> 8), byte(len(part))})
		_, _ = digest.Write(part)
	}
	date := first.SCTS.Time.UnixMilli()
	if date < 0 {
		date = 0
	}
	row := storedSMS{ID: hex.EncodeToString(digest.Sum(nil)), Address: message.From, Body: text, Date: date}
	if s.attempt != nil {
		row.RunID, row.Attempt = s.runID, s.attempt()
	}
	err = s.queue(row)
	if err == nil && fragments != "" {
		_ = os.Remove(fragments)
	}
	return err
}

func (s *smsStore) queue(row storedSMS) error {
	row.Subscription = s.subscription
	path := filepath.Join(s.directory, "message-"+row.ID+".json")
	if raw, err := os.ReadFile(path); err == nil {
		var existing storedSMS
		if json.Unmarshal(raw, &existing) == nil && existing.ID == row.ID && existing.Subscription == row.Subscription {
			s.signalFlush()
			return nil
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	row.Arrived = time.Now().UnixMilli()
	if err := saveRecord(path, row); err != nil {
		return err
	}
	s.signalFlush()
	return nil
}

func (s *smsStore) signalFlush() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *smsStore) flush(ctx context.Context) {
	files, err := os.ReadDir(s.directory)
	if err != nil {
		return
	}
	remaining := 8
	for _, file := range files {
		path := filepath.Join(s.directory, file.Name())
		if strings.HasPrefix(file.Name(), "parts-") {
			if info, err := file.Info(); err == nil && time.Since(info.ModTime()) > 48*time.Hour {
				_ = os.Remove(path)
			}
		}
		if file.IsDir() || (!strings.HasPrefix(file.Name(), "message-") && !strings.HasPrefix(file.Name(), "report-")) || remaining == 0 {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		// Queues from before the Go migration have no arrival field.
		var row storedSMS
		if json.Unmarshal(raw, &row) != nil {
			continue
		}
		if row.Arrived == 0 && !row.Report {
			info, err := file.Info()
			if err != nil {
				continue
			}
			row.Arrived = info.ModTime().UnixMilli()
			raw, err = json.Marshal(row)
			if err != nil {
				continue
			}
		}
		inserted, err := s.insert(ctx, raw, row)
		if err != nil {
			if s.emit != nil {
				s.emit(event{Kind: "sms-error", State: "archive"})
			}
			continue
		}
		if inserted && s.emit != nil {
			if !row.Sent && row.RunID == s.runID && row.Attempt != 0 {
				s.emit(event{Kind: "received", Attempt: row.Attempt})
			}
		}
		if os.Remove(path) == nil {
			remaining--
		}
	}
	if remaining == 0 {
		s.signalFlush()
	}
}

func (s *smsStore) insert(parent context.Context, payload []byte, row storedSMS) (bool, error) {
	ctx, done := context.WithTimeout(parent, 6*time.Second)
	defer done()
	if s.native != nil {
		return storeAndroidWFCSMS(ctx, s.native, row)
	}
	fields, err := s.card.transact(ctx, "store", base64.StdEncoding.EncodeToString(payload), "store")
	if err == nil && len(fields) == 1 {
		switch fields[0] {
		case "stored":
			return true, nil
		case "duplicate":
			return false, nil
		}
	}
	return false, errors.New("IMS inbox write failed")
}

func openAndroidSMSDatabase(path string) (*sql.DB, error) {
	source := (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_txlock=immediate&_pragma=busy_timeout(1500)&_pragma=trusted_schema(ON)"}).String()
	db, err := sql.Open("sqlite3", source)
	if err == nil {
		db.SetMaxOpenConns(1)
		db.SetConnMaxIdleTime(45 * time.Second)
	}
	return db, err
}

func storeAndroidWFCSMS(ctx context.Context, db *sql.DB, row storedSMS) (bool, error) {
	if !requestID.MatchString(row.ID) || row.Subscription < 0 || len(row.Address) > 128 || len(row.Body) > 40000 ||
		strings.ContainsRune(row.Address, 0) || strings.ContainsRune(row.Body, 0) ||
		!row.Report && row.Address == "" || row.Report && (!row.Sent || row.Status != 0 && row.Status != 64) {
		return false, errors.New("invalid Android SMS record")
	}
	kind, read, status := 1, 0, -1
	if row.Sent {
		kind, read, status = 2, 1, 32
	}
	// Keep the marker used by prior versions so pending spools and network
	// retransmissions are deduplicated across an upgrade.
	creator := "dev.zte.u30air.ims/" + row.ID
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var previous int64
	err = tx.QueryRowContext(ctx, "SELECT _id FROM sms WHERE creator=? AND sub_id=? AND type=? LIMIT 1",
		creator, row.Subscription, kind).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if row.Report {
		if previous == 0 {
			return false, errors.New("sent SMS is not archived yet")
		}
		if _, err = tx.ExecContext(ctx, "UPDATE sms SET status=? WHERE _id=?", row.Status, previous); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	if previous > 0 {
		return false, tx.Commit()
	}
	at := row.Arrived
	if at <= 0 {
		at = time.Now().UnixMilli()
	}
	thread, err := androidSMSThread(ctx, tx, row.Address, at)
	if err != nil {
		return false, err
	}
	added, err := tx.ExecContext(ctx, `INSERT INTO sms(thread_id,address,body,sub_id,date,date_sent,type,read,seen,status,creator)
VALUES(?,?,?,?,?,?,?,?,?,?,?)`, thread, row.Address, row.Body, row.Subscription, at, row.Date, kind, read, read, status, creator)
	if err != nil {
		return false, err
	}
	id, err := added.LastInsertId()
	if err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO words(_id,index_text,source_id,table_to_use) VALUES (?,?,?,1)", id, row.Body, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func androidSMSThread(ctx context.Context, tx *sql.Tx, address string, at int64) (int64, error) {
	var contact int64
	err := tx.QueryRowContext(ctx, "SELECT _id FROM canonical_addresses WHERE address=? COLLATE NOCASE ORDER BY _id LIMIT 1", address).Scan(&contact)
	if errors.Is(err, sql.ErrNoRows) {
		inserted, err := tx.ExecContext(ctx, "INSERT INTO canonical_addresses(address) VALUES (?)", address)
		if err != nil {
			return 0, err
		}
		contact, err = inserted.LastInsertId()
		if err != nil {
			return 0, err
		}
	} else if err != nil {
		return 0, err
	}
	recipients := fmt.Sprint(contact)
	var thread int64
	err = tx.QueryRowContext(ctx, "SELECT _id FROM threads WHERE recipient_ids=? ORDER BY _id LIMIT 1", recipients).Scan(&thread)
	if !errors.Is(err, sql.ErrNoRows) {
		return thread, err
	}
	inserted, err := tx.ExecContext(ctx, "INSERT INTO threads(recipient_ids,date) VALUES (?,?)", recipients, at)
	if err != nil {
		return 0, err
	}
	return inserted.LastInsertId()
}

func saveRecord(path string, value any) error {
	parent := filepath.Dir(path)
	file, err := os.CreateTemp(parent, ".receive-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(value)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(file.Name(), path); err != nil {
		return err
	}
	folder, err := os.Open(parent)
	if err != nil {
		return err
	}
	defer folder.Close()
	return folder.Sync()
}
