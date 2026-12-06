// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	ims "github.com/damonto/ims-go"
	"github.com/damonto/ims-go/ims/sms"
	pdu "github.com/warthog618/sms"
	"github.com/warthog618/sms/encoding/tpdu"
)

type storedSMS struct {
	ID           string `json:"id"`
	Address      string `json:"address"`
	Body         string `json:"body"`
	Subscription int    `json:"subscription"`
	Date         int64  `json:"date"`
	Sent         bool   `json:"sent,omitempty"`
	Report       bool   `json:"report,omitempty"`
	Status       int    `json:"status"`
	RunID        int64  `json:"runId,omitempty"`
	Attempt      uint64 `json:"attempt,omitempty"`
}

type smsStore struct {
	subscription int
	jar          string
	external     *platformSIM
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
	if err := saveRecord(filepath.Join(s.directory, "message-"+row.ID+".json"), row); err != nil {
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
		inserted, err := s.insert(ctx, raw)
		if err != nil {
			if s.external != nil && s.emit != nil {
				s.emit(event{Kind: "sms-error", State: "archive"})
			}
			continue
		}
		if inserted && s.emit != nil {
			var row storedSMS
			if json.Unmarshal(raw, &row) == nil && !row.Sent && row.RunID == s.runID && row.Attempt != 0 {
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

func (s *smsStore) insert(parent context.Context, payload []byte) (bool, error) {
	ctx, done := context.WithTimeout(parent, 6*time.Second)
	defer done()
	if s.external != nil {
		fields, err := s.external.transact(ctx, "store", base64.StdEncoding.EncodeToString(payload), "store")
		if err == nil && len(fields) == 1 {
			if fields[0] == "stored" || fields[0] == "duplicate" {
				return fields[0] == "stored", nil
			}
		}
		return false, errors.New("external inbox write failed")
	}
	proc := exec.CommandContext(ctx, "/system/bin/app_process64", "/system/bin", "dev.zte.u30air.WfcSmsStore")
	proc.Env = append(os.Environ(), "CLASSPATH="+s.jar)
	proc.Stdin = bytes.NewReader(append(payload, '\n'))
	response, err := proc.Output()
	if err == nil {
		switch strings.TrimSpace(string(response)) {
		case "stored":
			return true, nil
		case "duplicate":
			return false, nil
		}
	}
	return false, errors.New("Android inbox write failed")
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
