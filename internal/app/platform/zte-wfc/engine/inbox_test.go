package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/damonto/ims-go/ims/sms"
	pdu "github.com/warthog618/sms"
	"github.com/warthog618/sms/encoding/tpdu"
)

func TestMultipartSMSPersistsAcrossRestart(t *testing.T) {
	const sender = "+12025550123"
	body := strings.Repeat("分段短信", 30)
	encoded, err := pdu.Encode([]byte(body), pdu.From(sender), pdu.WithTemplate(tpdu.TPDU{
		Direction: tpdu.MT, SCTS: tpdu.Timestamp{Time: time.Now().UTC()},
	}))
	if err != nil || len(encoded) < 2 {
		t.Fatalf("prepare multipart fixture: %v", err)
	}
	dir := t.TempDir()
	receive := func() {
		for i := len(encoded) - 1; i >= 0; i-- {
			raw, err := encoded[i].MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
			receiver := smsStore{subscription: 1, directory: dir}
			if err := receiver.receive(t.Context(), sms.Incoming{From: sender, RawTPDU: raw}); err != nil {
				t.Fatal(err)
			}
		}
	}
	receive()
	receive()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || !strings.HasPrefix(files[0].Name(), "message-") {
		t.Fatalf("expected one queued SMS, got %v (%v)", files, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
	var got storedSMS
	if err != nil || json.Unmarshal(raw, &got) != nil || got.Body != body || got.Address != sender || got.Subscription != 1 {
		t.Fatalf("queued SMS did not survive a restart: %v", err)
	}
	queue := filepath.Join(dir, files[0].Name())
	if err := os.Remove(queue); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(queue, 0700); err != nil {
		t.Fatal(err)
	}
	for i, part := range encoded {
		raw, err := part.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		receiver := smsStore{subscription: 1, directory: dir}
		err = receiver.receive(t.Context(), sms.Incoming{From: sender, RawTPDU: raw})
		if (err != nil) != (i == len(encoded)-1) {
			t.Fatalf("fragment %d returned %v", i, err)
		}
	}
	fragments, err := filepath.Glob(filepath.Join(dir, "parts-*.json"))
	if err != nil || len(fragments) != 1 {
		t.Fatalf("the journal must keep all fragments after a failed final write: %v", err)
	}
}
