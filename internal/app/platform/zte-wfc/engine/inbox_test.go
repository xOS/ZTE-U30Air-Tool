package main

import (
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
