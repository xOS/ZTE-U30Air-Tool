package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/damonto/ims-go/ims/sms"
	pdu "github.com/warthog618/sms"
	"github.com/warthog618/sms/encoding/tpdu"
)

func TestIMSSMSDownlinkRefreshWaitsForReconnect(t *testing.T) {
	line := &imsLineLog{emit: func(event) {}}
	record := func(message string) {
		t.Helper()
		if err := line.Handle(t.Context(), slog.NewRecord(time.Now(), slog.LevelDebug, message, 0)); err != nil {
			t.Fatal(err)
		}
	}
	record("IMS downlink TCP fault")
	now := time.UnixMilli(line.downlinkFault.Load())
	var recovery downlinkRecovery
	if recovery.due(line, now.Add(4*time.Second)) || !recovery.due(line, now.Add(5*time.Second)) {
		t.Fatal("unexpected initial grace period for a reverse TCP failure")
	}
	now = now.Add(6 * time.Second)
	recovery.completed(now, 0)
	record("IMS RFC6223 keepalive sent")
	if recovery.due(line, now.Add(time.Minute)) || !recovery.due(line, now.Add(2*time.Minute)) {
		t.Fatal("successful registration or keepalive must not mask a failed downlink")
	}
	now = now.Add(2 * time.Minute)
	recovery.completed(now, 9*time.Minute)
	if recovery.due(line, now.Add(8*time.Minute)) || !recovery.due(line, now.Add(9*time.Minute)) {
		t.Fatal("carrier retry delay must take precedence")
	}
	record("received inbound IMS SIP MESSAGE")
	if recovery.due(line, now.Add(time.Hour)) {
		t.Fatal("refreshed after valid downlink traffic")
	}
	record("IMS downlink TCP fault")
	record("IMS downlink TCP connected")
	if recovery.due(line, now.Add(time.Hour)) {
		t.Fatal("refreshed after a replacement connection arrived")
	}
}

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

func TestTunnelReaderRequiresContinuouslyUnreadDatagram(t *testing.T) {
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	line := &imsLineLog{}
	line.socket.Store(socket)
	var progress receiveProgress
	now := time.Now()
	if progress.stalled(line, now) || progress.stalled(line, now.Add(time.Hour)) {
		t.Fatal("quiet socket considered stalled")
	}
	if _, err = socket.WriteToUDP([]byte("test"), socket.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for !udpDatagramPending(socket) {
		if time.Now().After(deadline) {
			t.Fatal("loopback datagram not visible to the receiver")
		}
		time.Sleep(time.Millisecond)
	}
	if progress.stalled(line, now) || progress.stalled(line, now.Add(39*time.Second)) || !progress.stalled(line, now.Add(40*time.Second)) {
		t.Fatal("wrong grace period")
	}
	var data [4]byte
	socket.SetReadDeadline(time.Now().Add(time.Second))
	if n, _, err := socket.ReadFromUDP(data[:]); err != nil || n != 4 || string(data[:]) != "test" {
		t.Fatal("monitor consumed datagram", err)
	}
	line.outerReads.Add(1)
	if progress.stalled(line, now.Add(time.Minute)) || progress.stalled(line, now.Add(time.Hour)) {
		t.Fatal("read progress ignored")
	}
}

type testWFCProbeTransport struct {
	request []byte
}

func (testWFCProbeTransport) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 6000}
}

func (t *testWFCProbeTransport) WritePacket(_ context.Context, packet []byte) error {
	t.request = append([]byte(nil), packet...)
	return nil
}

func (*testWFCProbeTransport) ReadPacket(context.Context) ([]byte, net.Addr, error) {
	return []byte("SIP/2.0 200 OK\r\nContent-Length: 0\r\n\r\n"), nil, nil
}

func (*testWFCProbeTransport) Close() error { return nil }

func TestWFCIMSProbeUsesSIPOptionsOnly(t *testing.T) {
	transport := &testWFCProbeTransport{}
	if code := wfcOptions(t.Context(), transport, net.IPv4(192, 0, 2, 2), "udp"); code != 200 {
		t.Fatalf("SIP response status = %d", code)
	}
	packet := string(transport.request)
	if !strings.HasPrefix(packet, "OPTIONS sip:192.0.2.2 SIP/2.0\r\n") || !strings.Contains(packet, "\r\nMax-Forwards: 0\r\n") {
		t.Fatalf("unexpected P-CSCF probe: %q", packet)
	}
}

func TestGoAndroidInboxWritesFTS3AndDeduplicates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mmssms.db")
	setup, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = setup.Exec(`
PRAGMA journal_mode=WAL;
CREATE TABLE sms (_id INTEGER PRIMARY KEY, thread_id INTEGER, address TEXT, body TEXT, sub_id INTEGER,
    date INTEGER, date_sent INTEGER, type INTEGER, read INTEGER, seen INTEGER, status INTEGER, creator TEXT);
CREATE TABLE canonical_addresses (_id INTEGER PRIMARY KEY, address TEXT);
CREATE TABLE threads (_id INTEGER PRIMARY KEY, recipient_ids TEXT, date INTEGER);
CREATE VIRTUAL TABLE words USING fts3(_id, index_text, source_id, table_to_use);
CREATE TRIGGER sms_words AFTER UPDATE ON sms BEGIN UPDATE words SET index_text = new.body WHERE source_id=new._id; END;
`)
	if err != nil {
		t.Fatal(err)
	}
	if err := setup.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := openAndroidSMSDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	row := storedSMS{ID: strings.Repeat("1", 64), Subscription: 4, Address: "+12025550123",
		Body: "Go message index", Date: 1000, Arrived: 2000, Sent: true}
	if inserted, err := storeAndroidWFCSMS(t.Context(), db, row); !inserted || err != nil {
		t.Fatalf("initial store: inserted=%v error=%v", inserted, err)
	}
	if inserted, err := storeAndroidWFCSMS(t.Context(), db, row); inserted || err != nil {
		t.Fatalf("duplicate store: inserted=%v error=%v", inserted, err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM words WHERE words MATCH 'message'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("FTS3 rows=%d error=%v", count, err)
	}
	row.Report, row.Status = true, 0
	if _, err := storeAndroidWFCSMS(t.Context(), db, row); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT status FROM sms").Scan(&count); err != nil || count != 0 {
		t.Fatalf("delivery status=%d error=%v", count, err)
	}
	if _, err := db.Exec("DROP TABLE words"); err != nil {
		t.Fatal(err)
	}
	row.ID, row.Report, row.Address = strings.Repeat("2", 64), false, "+12025550124"
	if inserted, err := storeAndroidWFCSMS(t.Context(), db, row); inserted || err == nil {
		t.Fatalf("index failure: inserted=%v error=%v", inserted, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM canonical_addresses").Scan(&count); err != nil || count != 1 {
		t.Fatalf("failed index write left a partial transaction: addresses=%d error=%v", count, err)
	}
}
