package app

import (
	"context"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	externalSMS "github.com/warthog618/sms"
	"github.com/warthog618/sms/encoding/tpdu"
	"local/zte-u30air-tool/internal/sms"
	"local/zte-u30air-tool/internal/statefile"
)

func TestOverviewExternalWiFiCallingUsesCurrentProfile(t *testing.T) {
	const device = "1-1/1/5"
	now := time.Now()
	status := object{"id": device, "operatorName": "中国电信", "sampledAt": now.UnixMilli()}
	ui := &webUI{}
	ui.externalCellular.Store(device, externalCellularSample{status: status, profileKey: "current"})
	calling := func() object {
		return asObject(ui.overviewExternalCellular(now)[0]["wifiCalling"])
	}
	runtime := &externalWFCRuntime{}
	ui.externalWFC.Store(device, runtime)
	if got := calling(); got != nil {
		t.Fatalf("Wi-Fi Calling shown for a disabled line: %v", got)
	}
	profile := wfcSMSProfile{slot: -1, subscription: 0, key: "current"}
	runtime.sms.profile = profile
	runtime.sms.state = "waiting-network"
	if got := calling(); got["enabled"] != true || got["underlayAvailable"] != false {
		t.Fatalf("enabled line without a connection was not shown: %v", got)
	}
	runtime.sms.underlay = "cellular"
	process := &wfcSMSProcess{profile: profile}
	runtime.sms.process = process
	runtime.sms.applyLiveEvent(process, wfcSMSEvent{Kind: "state", Attempt: 1, State: "ready", Tunnel: true}, now)
	runtime.sms.applyLiveEvent(process, wfcSMSEvent{Kind: "received", Attempt: 1}, now)
	live := calling()
	if sms := asObject(live["wifiSMS"]); live["underlayAvailable"] != true || sms["registered"] != true || sms["receivedAt"] != now.UnixMilli() {
		t.Fatalf("live registration and delivery evidence missing: %v", live)
	}
	runtime.sms.profile.key = "different"
	if got := calling(); got != nil || status["wifiCalling"] != nil {
		t.Fatalf("state from another profile appeared in the overview: %v", got)
	}
}

func TestExternalESIMEIDWithUSBResponseFraming(t *testing.T) {
	const eid = "89044045846727494812345678901234"
	replies := map[string]string{
		`AT+CCHO="` + zteISDR + `"`:             "\n+CCHO: 2\n\nOK\n",
		`AT+CGLA=2,22,"82E2910006BF3E035C015A"`: "\n+CGLA: 46,\"BF3E125A10" + eid + "9000\"\n\nOK\n",
		`AT+CCHC=2`:                             "\nOK\n",
	}
	card := esimAPDU{aid: zteISDR, external: func(_ context.Context, command string) (string, error) {
		reply, ok := replies[command]
		if !ok {
			t.Fatalf("unexpected command %q", command)
		}
		delete(replies, command)
		return reply, nil
	}}
	ctx := context.Background()
	ui := &webUI{}
	if got, err := ui.readESIMEIDOnModem(ctx, card); got != eid || err != nil || len(replies) != 0 {
		t.Fatalf("failed to read EID and close the USB AT channel: %q, %v", got, err)
	}
	for _, want := range []error{errExternalATRejected, context.DeadlineExceeded} {
		card.external = func(context.Context, string) (string, error) { return "", want }
		if got, err := ui.readESIMEIDOnModem(ctx, card); got != "" || !errors.Is(err, want) {
			t.Fatalf("lost eUICC probe failure %v: %q, %v", want, got, err)
		}
	}
}

func TestESIMProfileSizesAreMatchedToICCID(t *testing.T) {
	const sizeReply = "BF2D49A047E3115A0A986800214365870921439F25026000E3125A0A986800214365870921F3" +
		"9F2503008400E30C5A0A98680000000000563412E3105A0A986800214365870921539F250180"
	apdu := func(data string) string {
		return fmt.Sprintf("+CGLA: %d,\"%s\"\nOK", len(data), data)
	}
	exchanges := map[string]string{
		`AT+CCHO="` + zteISDR + `"`:                 "+CCHO: 2\nOK",
		`AT+CGLA=2,26,"82E2910008BF2D055C035A9F25"`: apdu(sizeReply[:40] + "6138"),
		`AT+CGLA=2,10,"82C0000038"`:                 apdu(sizeReply[40:] + "9000"),
		"AT+CCHC=2":                                 "OK",
	}
	chip := esimAPDU{aid: zteISDR, external: func(_ context.Context, command string) (string, error) {
		reply, ok := exchanges[command]
		if !ok {
			t.Fatalf("unexpected command %q", command)
		}
		delete(exchanges, command)
		return reply, nil
	}}
	profiles := []object{
		{"iccid": "89860000000000654321"},
		{"iccid": "8986001234567890123"},
		{"iccid": "89860012345678901234"},
		{"iccid": "89860012345678901235"},
	}
	chip.addProfileSizes(context.Background(), profiles)
	if len(exchanges) != 0 || profiles[0]["sizeBytes"] != nil || profiles[1]["sizeBytes"] != int64(33792) ||
		profiles[2]["sizeBytes"] != int64(24576) || profiles[3]["sizeBytes"] != nil {
		t.Fatalf("incorrect size readback: %v", profiles)
	}
	raw, err := hex.DecodeString(sizeReply)
	if err != nil || esimProfileSizes(raw[:len(raw)-1]) != nil {
		t.Fatal("an incomplete card response was accepted")
	}
}

func TestExternalESIMWaitsForTargetIdentity(t *testing.T) {
	target, previous := "89860012345678901234", "89860098765432101234"
	if externalProfileReady("enable", target, previous, "READY") || externalProfileReady("enable", target, target, "NOT READY") {
		t.Fatal("stale or unready SIM confirmed a profile switch")
	}
	if !externalProfileReady("enable", target, target, "SIM PIN") || !externalProfileReady("disable", target, previous, "READY") {
		t.Fatal("the modem reported the expected profile change")
	}
}

func TestESIMProfileWritesUseCardReadback(t *testing.T) {
	const eid = "89044045846727494812345678901234"
	const iccid = "89860012345678901234"
	const engine = `#!/bin/sh
case "$2" in
list)
  if [ -e "$0.profile" ]; then
    printf '%s\n' '{"type":"lpa","payload":{"code":0,"data":[{"iccid":"89860012345678901234","profileState":"disabled"}]}}'
  else
    printf '%s\n' '{"type":"lpa","payload":{"code":0,"data":[]}}'
  fi
  ;;
delete)
  printf 'delete\n' >> "$0.writes"
  printf '%s\n' '{"type":"apdu","payload":{"func":"logic_channel_open","param":"A0000005591010FFFFFFFF8900000100"}}'
  read -r reply
  printf '%s\n' '{"type":"apdu","payload":{"func":"transmit","param":"82E29100"}}'
  read -r reply
  rm "$0.profile"
  exit 1
  ;;
download)
  printf 'download\n' >> "$0.writes"
  printf '%s\n' '{"type":"progress","payload":{"message":"es8p_meatadata_parse","data":{"iccid":"89860012345678901234F"}}}'
  printf '%s\n' '{"type":"progress","payload":{"message":"es10b_load_bound_profile_package"}}'
  : > "$0.profile"
  exit 1
  ;;
esac
`
	path := filepath.Join(t.TempDir(), "lpac-test")
	if err := os.WriteFile(path, []byte(engine), 0700); err != nil {
		t.Fatal(err)
	}
	u := &webUI{lpacPath: path}
	card := esimAPDU{aid: zteISDR, external: func(_ context.Context, command string) (string, error) {
		switch command {
		case `AT+CCHO="` + zteISDR + `"`:
			return "\n+CCHO: 2\n\nOK\n", nil
		case `AT+CGLA=2,22,"82E2910006BF3E035C015A"`:
			return "\n+CGLA: 46,\"BF3E125A10" + eid + "9000\"\n\nOK\n", nil
		case `AT+CGLA=2,8,"82E29100"`:
			return "\n+CGLA: 4,\"9000\"\n\nOK\n", nil
		case `AT+CGLA=2,26,"82E2910008BF2D055C035A9F25"`:
			return "\n+CGLA: 4,\"6A88\"\n\nOK\n", nil
		case "AT+CCHC=2":
			return "\nOK\n", nil
		default:
			t.Fatalf("unexpected command %q", command)
			return "", nil
		}
	}}
	ctx := context.Background()
	download := []string{"profile", "download", "-a", "LPA:1$example.com$fixture"}
	remove := []string{"profile", "delete", iccid}
	if result, err := u.runESIMAction(ctx, card, "89044045846727494812345678901235", "example.com", download); result != nil || err == nil {
		t.Fatalf("wrong EID accepted: %v, %v", result, err)
	}
	if result, err := u.runESIMAction(ctx, card, eid, "example.com", download); err != nil || result["profileResult"] != "verified" || result["downloadICCID"] != iccid {
		t.Fatalf("installed profile was not verified after the reply was lost: %v, %v", result, err)
	}
	for range 2 {
		result, err := u.runESIMAction(ctx, card, eid, "", remove)
		if err != nil || result["profileResult"] != "verified" || len(result["profiles"].([]object)) != 0 {
			t.Fatalf("absent profile was not verified after the reply was lost: %v, %v", result, err)
		}
	}
	if writes, err := os.ReadFile(path + ".writes"); err != nil || string(writes) != "download\ndelete\n" {
		t.Fatalf("writes were repeated or sent to the wrong EID: %q, %v", writes, err)
	}
}

func TestESIMNotificationManagementLifecycle(t *testing.T) {
	const (
		eidSE0 = "89044045846727494812345678900001"
		eidSE1 = "89044045846727494812345678900002"
		iccid  = "89860012345678901234"
	)
	dir := t.TempDir()
	stateSE0 := filepath.Join(dir, "se0.json")
	stateSE1 := filepath.Join(dir, "se1.json")
	logFile := filepath.Join(dir, "ops.log")
	if err := os.WriteFile(stateSE0, []byte(`[{"seqNumber":9,"profileManagementOperation":"delete","notificationAddress":"smdp.example.com","iccid":"`+iccid+`F"},{"seqNumber":12,"profileManagementOperation":"enable","notificationAddress":"enable.example.com","iccid":"`+iccid+`"},{"seqNumber":14,"profileManagementOperation":"disable","notificationAddress":"fail.example.com","iccid":"`+iccid+`"},{"seqNumber":15,"profileManagementOperation":"install","notificationAddress":"","iccid":null}]`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stateSE1, []byte(`[{"seqNumber":20,"profileManagementOperation":"install","notificationAddress":"se1.example.com:8443","iccid":"`+iccid+`"}]`), 0600); err != nil {
		t.Fatal(err)
	}

	engine := `#!/bin/sh
if [ "$LPAC_CUSTOM_ISD_R_AID" = "` + zteESIMAIDs[0] + `" ]; then
  FILE="` + stateSE0 + `"
elif [ "$LPAC_CUSTOM_ISD_R_AID" = "` + zteESIMAIDs[1] + `" ]; then
  FILE="` + stateSE1 + `"
else
  exit 1
fi
case "$1:$2" in
notification:list)
  DATA=$(cat "$FILE")
  printf '{"type":"lpa","payload":{"code":0,"message":"success","data":%s}}\n' "$DATA"
  ;;
notification:process)
  REMOVE=0
  if [ "$3" = "-r" ]; then
    REMOVE=1
    SEQ="$4"
  else
    SEQ="$3"
  fi
  printf 'process:%s:%s:%s\n' "$LPAC_CUSTOM_ISD_R_AID" "$REMOVE" "$SEQ" >> "` + logFile + `"
  if [ "$SEQ" = "14" ]; then
    printf '{"type":"progress","payload":{"code":0,"message":"es9p_handle_notification","data":"14"}}\n'
    printf '{"type":"lpa","payload":{"code":-1,"message":"es9p_handle_notification","data":""}}\n'
    exit 1
  fi
  if [ "$REMOVE" = "1" ] && [ "$SEQ" = "12" ]; then
    printf '%s\n' '[{"seqNumber":9,"profileManagementOperation":"delete","notificationAddress":"smdp.example.com","iccid":"` + iccid + `F"},{"seqNumber":14,"profileManagementOperation":"disable","notificationAddress":"fail.example.com","iccid":"` + iccid + `"},{"seqNumber":15,"profileManagementOperation":"install","notificationAddress":"","iccid":null}]' > "$FILE"
  fi
  printf '{"type":"lpa","payload":{"code":0,"message":"success","data":null}}\n'
  ;;
notification:remove)
  SEQ="$3"
  printf 'remove:%s:%s\n' "$LPAC_CUSTOM_ISD_R_AID" "$SEQ" >> "` + logFile + `"
  printf '{"type":"apdu","payload":{"func":"logic_channel_open","param":"%s"}}\n' "$LPAC_CUSTOM_ISD_R_AID"
  read -r reply
  printf '{"type":"apdu","payload":{"func":"transmit","param":"82E29100"}}\n'
  read -r reply
  printf '%s\n' '[{"seqNumber":9,"profileManagementOperation":"delete","notificationAddress":"smdp.example.com","iccid":"` + iccid + `F"},{"seqNumber":14,"profileManagementOperation":"disable","notificationAddress":"fail.example.com","iccid":"` + iccid + `"}]' > "$FILE"
  exit 1
  ;;
esac
`
	lpac := filepath.Join(dir, "lpac-notif")
	if err := os.WriteFile(lpac, []byte(engine), 0700); err != nil {
		t.Fatal(err)
	}

	atReply := func(command string) (string, error) {
		switch command {
		case `AT+CCHO="` + zteESIMAIDs[0] + `"`:
			return "+CCHO: 2\nOK\n", nil
		case `AT+CCHO="` + zteESIMAIDs[1] + `"`:
			return "+CCHO: 3\nOK\n", nil
		case `AT+CCHO="` + zteISDR + `"`:
			return "ERROR\n", errExternalATRejected
		case `AT+CGLA=2,22,"82E2910006BF3E035C015A"`:
			return `+CGLA: 46,"BF3E125A10` + eidSE0 + `9000"` + "\nOK\n", nil
		case `AT+CGLA=3,22,"83E2910006BF3E035C015A"`:
			return `+CGLA: 46,"BF3E125A10` + eidSE1 + `9000"` + "\nOK\n", nil
		case `AT+CGLA=2,8,"82E29100"`:
			return `+CGLA: 4,"9000"` + "\nOK\n", nil
		case "AT+CCHC=2", "AT+CCHC=3":
			return "OK\n", nil
		default:
			return "", fmt.Errorf("unexpected AT command %q", command)
		}
	}

	u := &webUI{
		zteB14:   true,
		lpacPath: lpac,
		command: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if len(args) >= 2 && strings.HasPrefix(args[1], "AT+") {
				out, err := atReply(args[1])
				return []byte(out), err
			}
			for _, arg := range args {
				if idx := strings.Index(arg, "AT+"); idx >= 0 {
					cmd := strings.Trim(strings.Fields(arg[idx:])[0], "'\"")
					out, err := atReply(cmd)
					return []byte(out), err
				}
			}
			return nil, fmt.Errorf("unexpected system command %s %v", name, args)
		},
	}

	// Test 1: list notifications across SE0 + SE1 on external bridge & auto-clean enable/disable
	items0, err := u.listESIMNotificationsOnModem(t.Context(), esimAPDU{aid: zteESIMAIDs[0], external: func(_ context.Context, cmd string) (string, error) {
		return atReply(cmd)
	}}, eidSE0)
	if err != nil {
		t.Fatalf("listESIMNotificationsOnModem(SE0) error = %v", err)
	}
	if len(items0) != 3 {
		t.Fatalf("len(items0) = %d, want 3 (seq 12 auto-cleaned, seq 14 kept after failed clean): %v", len(items0), items0)
	}
	if items0[0]["seqNumber"] != int64(15) || items0[0]["canRetry"] != false || items0[0]["se"] != 1 ||
		items0[1]["seqNumber"] != int64(14) || items0[1]["event"] != "disable" || items0[1]["canRetry"] != true ||
		items0[2]["seqNumber"] != int64(9) || items0[2]["iccid"] != iccid || items0[2]["event"] != "delete" {
		t.Fatalf("unexpected mapped items: %+v", items0)
	}

	// Test 2: retry notification without address fails, valid notification succeeds
	bridge0 := esimAPDU{aid: zteESIMAIDs[0], external: func(_ context.Context, cmd string) (string, error) {
		return atReply(cmd)
	}}
	if _, err := u.manageESIMNotification(t.Context(), bridge0, eidSE0, "notification-retry", 15); err == nil {
		t.Fatal("retried notification with empty SM-DP+ address")
	}
	if _, err := u.manageESIMNotification(t.Context(), bridge0, eidSE0, "notification-retry", 999); err == nil {
		t.Fatal("retried nonexistent notification sequence")
	}
	retried, err := u.manageESIMNotification(t.Context(), bridge0, eidSE0, "notification-retry", 9)
	if err != nil || retried["notice"] != "通知已重新发送" {
		t.Fatalf("retry seq 9 failed: %v, %v", retried, err)
	}

	// Test 3: remove notification requires confirmation, verifies via card readback, and deduplicates receipt
	if _, err := u.esim(t.Context(), object{"action": "notification-remove", "slot": "0", "aid": zteESIMAIDs[0], "eid": eidSE0, "seqNumber": 15}); err == nil {
		t.Fatal("removed notification without confirmation")
	}
	removeInput := object{
		"action":    "notification-remove",
		"requestID": "fedcba9876543210fedcba9876543210",
		"seqNumber": 15,
	}
	removed, err := u.esimReceipts.apply(t.Context(), removeInput, func(opCtx context.Context, _ object) (object, error) {
		return u.manageESIMNotification(opCtx, bridge0, eidSE0, "notification-remove", 15)
	})
	if err != nil || removed["notificationResult"] != "verified" || len(removed["notifications"].([]object)) != 2 {
		t.Fatalf("remove seq 15 readback failed: %v, %v", removed, err)
	}
	replayed, err := u.esimReceipts.apply(t.Context(), removeInput, func(context.Context, object) (object, error) {
		t.Fatal("replayed notification-remove executed twice")
		return nil, nil
	})
	if err != nil || replayed["notificationResult"] != "verified" {
		t.Fatalf("replayed receipt mismatch: %v, %v", replayed, err)
	}

	// Verify SE1 host:port validation works for notification-list
	items1, err := u.listESIMNotificationsOnModem(t.Context(), esimAPDU{aid: zteESIMAIDs[1], external: func(_ context.Context, cmd string) (string, error) {
		return atReply(cmd)
	}}, eidSE1)
	if err != nil || len(items1) != 1 || items1[0]["canRetry"] != true || items1[0]["se"] != 2 {
		t.Fatalf("SE1 host:port notification failed: %v, %v", items1, err)
	}
}

func TestESIMHTTPTrustsGSMARootCIAndRejectsUntrusted(t *testing.T) {
	pool := esimRootCAs()
	rest := esimRootCIPEM
	parsed := 0
	foundGSMARSP2 := false
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatalf("parse embedded GSMA Root CI cert %d: %v", parsed, err)
		}
		parsed++
		if strings.Contains(cert.Subject.CommonName, "GSM Association - RSP2 Root CI1") {
			foundGSMARSP2 = true
			if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}); err != nil {
				t.Fatalf("GSMA RSP2 Root CI1 did not verify against esimRootCAs: %v", err)
			}
		}
	}
	if parsed < 7 || !foundGSMARSP2 {
		t.Fatalf("unexpected embedded GSMA Root CI count=%d foundGSMARSP2=%v", parsed, foundGSMARSP2)
	}

	if got := validESIMNotificationHost(" rsp-3098.idemia.io "); got != "rsp-3098.idemia.io" {
		t.Fatalf("validESIMNotificationHost space trim = %q", got)
	}
	if got := validESIMNotificationHost("smdp .orange.pl"); got != "smdp.orange.pl" {
		t.Fatalf("validESIMNotificationHost embedded space = %q", got)
	}

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gsma/rsp2/es9plus/handleNotification" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer tlsSrv.Close()
	srvAddr := tlsSrv.Listener.Addr().(*net.TCPAddr)

	// Dialer returning loopback IP must be blocked by SSRF public-IP check.
	privateDial := func(_ context.Context, network, _ string) (net.Conn, error) {
		return net.Dial(network, srvAddr.String())
	}
	srvPool := x509.NewCertPool()
	srvPool.AddCert(tlsSrv.Certificate())
	blocked := esimHTTPRequest(t.Context(), "rsp.example.com", object{
		"url":     "https://rsp .example.com/gsma/rsp2/es9plus/handleNotification",
		"tx":      hex.EncodeToString([]byte(`{}`)),
		"headers": []any{"Content-Type: application/json", "User-Agent: gsma-rsp-lpad", "X-Admin-Protocol: gsma/rsp/v2.2.0"},
	}, srvPool, privateDial)
	if stockInt(blocked, "rcode") != 0 {
		t.Fatalf("expected private/loopback remote addr to be rejected, got %v", blocked)
	}
}

func TestDownloadedESIMProfileRequiresNewMatchingICCID(t *testing.T) {
	const existing, expected, unrelated = "89860012345678901234", "89860012345678901235", "89860012345678901236"
	before := []object{{"iccid": existing}}
	after := append(slices.Clone(before), object{"iccid": unrelated})
	if downloadedESIMProfile(before, after, expected, true) != "" ||
		downloadedESIMProfile(before, after, existing, true) != "" ||
		downloadedESIMProfile(before, after, "", false) != "" {
		t.Fatal("an unrelated or already installed profile was incorrectly confirmed")
	}
	after = append(after, object{"iccid": expected})
	if downloadedESIMProfile(before, after, "", true) != "" ||
		downloadedESIMProfile(before, after, expected, false) != expected {
		t.Fatal("verification failed to attribute the readback to the expected ICCID")
	}
}

func TestESIMWriteReceiptPreventsReplayAfterDisconnect(t *testing.T) {
	req := object{"action": "download", "requestID": "0123456789abcdef0123456789abcdef", "activationCode": "fixture"}
	receipts := &esimWriteReceipts{}
	ctx, disconnect := context.WithCancel(context.Background())
	started, finish := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		_, err := receipts.apply(ctx, req, func(writeCtx context.Context, _ object) (object, error) {
			close(started)
			<-finish
			return object{"profileResult": "verified"}, writeCtx.Err()
		})
		first <- err
	}()
	<-started
	disconnect()
	unexpected := func(context.Context, object) (object, error) {
		t.Fatal("replayed write was executed again")
		return nil, nil
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := receipts.apply(canceled, req, unexpected); err != context.Canceled {
		t.Fatalf("canceled replay did not stop waiting: %v", err)
	}
	close(finish)
	if err := <-first; err != nil {
		t.Fatalf("disconnect canceled the original write: %v", err)
	}
	if result, err := receipts.apply(context.Background(), req, unexpected); err != nil || result["profileResult"] != "verified" {
		t.Fatalf("replay did not return the original receipt: %v, %v", result, err)
	}
	changed := object{"action": req["action"], "requestID": req["requestID"], "activationCode": "different"}
	if _, err := receipts.apply(context.Background(), changed, unexpected); err == nil {
		t.Fatal("a different write used an existing receipt")
	}
}

func TestExternalModemRenamePersistsAcrossAddressAndSIMChanges(t *testing.T) {
	const imei = "123456789012341"
	u := webUI{app: &app{dir: t.TempDir()}}
	send := func(_ context.Context, command string) (string, error) {
		if command != "AT+CGSN" {
			t.Fatalf("rename must only read the modem identity, got %q", command)
		}
		return imei + "\nOK\n", nil
	}
	ctx := context.Background()
	if _, err := u.applyExternalChoice(ctx, "1-1/1/4", send, object{"action": "rename", "value": "  扩展一号  "}); err != nil {
		t.Fatal(err)
	}
	reloaded := webUI{app: u.app}
	identity := object{"imei": imei, "iccid": "8986000000000000001"}
	if value := reloaded.externalSavedValues(identity)["name"]; value != "扩展一号" {
		t.Fatalf("reloaded name = %q", value)
	}
	if val := reloaded.externalSavedValues(object{"imei": "123456789012342"})["name"]; val != "" {
		t.Fatal("another modem inherited the saved name")
	}
	if _, err := reloaded.applyExternalChoice(ctx, "1-1/1/7", send, object{"action": "rename", "value": ""}); err != nil {
		t.Fatal(err)
	}
	if name := reloaded.externalSavedValues(identity)["name"]; name != "" {
		t.Fatalf("name was not cleared: %q", name)
	}
}

func TestExternalNativeEIDRequiresAValidResponse(t *testing.T) {
	const eid = "89044045846727494812345678901234"
	for _, test := range []struct{ raw, want string }{
		{`+QESIM: "eid",0,"` + eid + `"`, eid},
		{`+QESIM: "eid","` + eid + `"`, eid},
		{`+QESIM: "eid",1,"` + eid + `"`, ""},
		{`+QESIM: "eid",0,"89860012345678901234"`, ""},
	} {
		got := readExternalNativeEID(context.Background(), func(context.Context, string) (string, error) { return test.raw, nil })
		if got != test.want {
			t.Errorf("EID from %q = %q, want %q", test.raw, got, test.want)
		}
	}
}

func TestExternalWFCReadsFullSIMApplicationWithoutClaimingRegistration(t *testing.T) {
	const aid = "A0000000871002FF86FFFF89FFFF"
	replies := map[string]string{
		"AT+CRSM=178,12032,1,4,0": `+CRSM: 144,0,"61104F0E` + aid + `FFFF"`,
		"AT+CRSM=178,12032,2,4,0": "+CRSM: 106,131",
		`AT+CCHO="` + aid + `"`:   "+CCHO: 2\nOK\n",
		"AT+CCHC=2":               "OK\n",
	}
	closed := false
	result := externalWFCReadiness(context.Background(), func(_ context.Context, command string) (string, error) {
		reply, ok := replies[command]
		if !ok {
			t.Fatalf("unexpected SIM command %q", command)
		}
		closed = closed || command == "AT+CCHC=2"
		return reply, nil
	})
	if !closed || result["usim"] != "accessible" || result["isim"] != "not-listed" || result["registered"] != nil {
		t.Fatalf("unexpected Wi-Fi Calling readiness %v (closed=%t)", result, closed)
	}
}

func TestExternalNotificationSource(t *testing.T) {
	devices := map[string]externalModuleConfig{"modem": {Module: map[string]string{"name": "工作线路 · A"}}}
	for _, row := range []struct{ key, label, want string }{
		{"modem", "LTE Modem · 1-1", "工作线路 · A"},
		{"other", "LTE Modem · 2-1", "LTE Modem"},
		{"other", "", "扩展设备"},
	} {
		if got := externalLineName(devices, row.key, row.label); got != row.want {
			t.Errorf("source %q, want %q", got, row.want)
		}
	}
}

func TestExternalLineDefaultsPreserveSavedValues(t *testing.T) {
	defaults := externalNotificationSettings(settings{Key: "test"}, nil)
	if defaults.Enabled || !defaults.callPolicy().Enabled || !defaults.AutoReject || defaults.AutoAnswer {
		t.Fatal("unexpected default external-line policy")
	}
	prefs := externalNotificationSettings(settings{Key: "test", Enabled: true}, map[string]string{"sms-forward": "0", "call-notify": "0", "call-answer": "1"})
	if !prefs.Enabled || prefs.callPolicy().Enabled || prefs.AutoReject || !prefs.AutoAnswer {
		t.Fatal("saved values must override the external-line defaults")
	}
}

func TestExternalWFCSettingsKeepProxiesPerModemAndSIM(t *testing.T) {
	const imei, iccid = "123456789012341", "89860012345678901234"
	u := webUI{app: &app{dir: t.TempDir()}}
	line := object{"imei": imei, "iccid": iccid}
	if _, err := u.externalWFCSettings(line, object{"action": "save", "name": "测试", "url": "socks5://localhost:1080",
		"username": "user", "proxyPassword": "secret"}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.externalWFCSettings(line, object{"action": "settings", "name": "测试", "underlay": "cellular", "proxyEnabled": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.externalWFCSettings(line, object{"action": "enable", "enabled": true}); err != nil {
		t.Fatal(err)
	}
	reopened := webUI{app: u.app}
	loaded, err := reopened.externalWFCSettings(line, object{"action": "list"})
	if err != nil || !loaded.Enabled || !loaded.ProxyEnabled || loaded.Underlay != "cellular" || loaded.Proxies["测试"].Password != "secret" {
		t.Fatalf("failed to reload external settings: %v", err)
	}
	other, err := reopened.externalWFCSettings(object{"imei": imei, "iccid": "89860012345678905678"}, object{"action": "list"})
	if err != nil || other.Enabled || other.ProxyEnabled || len(other.Proxies) != 0 || other.Underlay != "auto" {
		t.Fatal("proxy configuration leaked to another Profile")
	}
	if cfg, err := reopened.externalWFCSettings(line, object{"action": "settings", "name": "测试", "underlay": "cellular", "proxyEnabled": false}); err != nil || cfg.ProxyEnabled || len(cfg.Proxies) != 1 {
		t.Fatal("disabling the proxy should keep saved entries")
	}
}

func TestNativeWFCNetworkChoiceBelongsToProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sim-data.json")
	u := webUI{simDataPath: path}
	for profile, mode := range map[string]string{"first": "external", "third": "wifi", "fourth": "auto"} {
		if _, err := u.nativeWFCUnderlay(profile, object{"underlay": mode}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := u.nativeWFCSIPTransport("first", object{"sipTransport": "udp"}); err != nil {
		t.Fatal(err)
	}
	reloaded := webUI{simDataPath: path}
	for profile, want := range map[string]string{"first": "external", "second": "auto", "third": "wifi", "fourth": "auto"} {
		got, err := reloaded.nativeWFCUnderlay(profile, nil)
		if err != nil || got != want {
			t.Fatalf("%s: got network %q, want %q, err %v", profile, got, want, err)
		}
	}
	for profile, want := range map[string]string{"first": "udp", "second": "tcp"} {
		got, err := reloaded.nativeWFCSIPTransport(profile, nil)
		if err != nil || got != want {
			t.Fatalf("%s: got SIP transport %q, want %q, err %v", profile, got, want, err)
		}
	}
	if _, err := reloaded.nativeWFCUnderlay("first", object{"underlay": "cellular"}); err == nil {
		t.Fatal("the built-in line cannot route its Wi-Fi Calling over its own cellular data")
	}
}

func TestNativeWFCAutoPrefersValidatedWiFiThenExtension(t *testing.T) {
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	loopback := slices.IndexFunc(interfaces, func(iface net.Interface) bool { return iface.Flags&net.FlagLoopback != 0 })
	if loopback < 0 {
		t.Skip("no loopback interface for the extension fixture")
	}
	iface := interfaces[loopback]
	wifi := "NetworkAgentInfo{network{104} InterfaceName: wlan0 DnsAddresses: [ /192.0.2.4 ] Transports: WIFI Capabilities: INTERNET&VALIDATED }"
	status := "Wifi is connected to example"
	ui := &webUI{
		externalUSBLink: &externalUSBLink{iface: iface.Name, index: iface.Index,
			address: netip.MustParsePrefix("192.0.2.30/24"), gateway: netip.MustParseAddr("192.0.2.1")},
		command: func(_ context.Context, name string, args ...string) ([]byte, error) {
			switch {
			case name == "/system/bin/dumpsys" && slices.Contains(args, "connectivity"):
				return []byte(wifi), nil
			case name == "/system/bin/cmd" && slices.Equal(args, []string{"wifi", "status"}):
				return []byte(status), nil
			default:
				return nil, fmt.Errorf("unexpected command %s %v", name, args)
			}
		},
	}
	check := func(preference, source, device string) {
		t.Helper()
		got, network := ui.resolveNativeWFCNetwork(t.Context(), preference)
		if got != source || network.Interface != device {
			t.Fatalf("%s: source %q, network %+v, want %s/%s", preference, got, network, source, device)
		}
	}
	check("auto", "wifi", "wlan0")
	check("external", "external", iface.Name)
	wifi = strings.Replace(wifi, "INTERNET&VALIDATED", "INTERNET", 1)
	check("auto", "external", iface.Name)
	check("wifi", "wifi", "wlan0")
	ui.externalUSBLink = nil
	check("external", "", "")
	check("auto", "wifi", "wlan0")
	status, wifi = "Wifi is disabled", ""
	check("auto", "", "")
}

func TestExternalIMSSMSStaysInSelectedLineInbox(t *testing.T) {
	u := webUI{app: &app{dir: t.TempDir()}}
	identity := object{"imei": "123456789012341", "iccid": "89860012345678901234"}
	modem := externalUSBModem{id: "1-1/1/2", product: "USB modem"}
	message := []byte(fmt.Sprintf(`{"id":"%s","address":"+15551234567","body":"IMS test","date":1700000000000}`, strings.Repeat("a", 64)))
	if got := u.storeExternalWFCSMS(modem, identity, message); got != "stored" {
		t.Fatalf("first capture: %s", got)
	}
	if got := u.storeExternalWFCSMS(modem, identity, message); got != "duplicate" {
		t.Fatalf("retransmission: %s", got)
	}
	reopened := webUI{app: u.app}
	for _, tc := range []struct {
		device string
		count  int
	}{{externalKey(stockText(identity, "imei")), 1}, {externalKey("123456789012342"), 0}} {
		view, err := reopened.consoleSMSList(object{"source": "external", "device": tc.device, "filter": "unread"})
		records, _ := view["records"].([]object)
		if err != nil || len(records) != tc.count {
			t.Fatalf("external inbox count=%d, want %d: %v", len(records), tc.count, err)
		}
	}
}

func TestExternalIMSCallAndSMSReachBarkIndependently(t *testing.T) {
	titles := make(chan string, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data map[string]string
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil || r.URL.Path != "/push" || data["level"] != "active" {
			http.Error(w, "bad payload", http.StatusBadRequest)
			return
		}
		if data["group"] == callAlertGroup && strings.HasSuffix(data["title"], "· 来电") {
			if data["title"] != "工作线路 · Wi-Fi Calling · 来电" {
				t.Errorf("unexpected call title %q", data["title"])
			}
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		titles <- data["title"]
		_, _ = w.Write([]byte(`{"code":200}`))
	}))
	defer server.Close()
	u := &webUI{app: &app{dir: t.TempDir(), client: server.Client(), config: settings{Server: server.URL, Key: "fixture", Enabled: true, Prefix: "新短信"}}}
	identity := object{"imei": "123456789012341", "iccid": "89860012345678901234"}
	if err := u.saveExternalChoice(identity, "name", "工作线路"); err != nil {
		t.Fatal(err)
	}
	modem := externalUSBModem{id: "usb", product: "External modem"}
	callEvent := func(state string) {
		t.Helper()
		payload := fmt.Appendf(nil, `{"id":"%s","state":"%s","number":"+15551234567","at":1700000000000}`, strings.Repeat("a", 64), state)
		if err := u.storeExternalIMSCall(modem, identity, 1, payload); err != nil {
			t.Fatal(err)
		}
	}
	callEvent("ringing")
	callEvent("ringing")
	if tasks, _ := u.externalCallSnapshot(modem.id); len(tasks) != 1 || tasks[0].Transport != "ims" {
		t.Fatalf("IMS call task: %+v", tasks)
	}
	callEvent("rejected")
	callEvent("ended")
	message := fmt.Appendf(nil, `{"id":"%s","address":"+15551234567","body":"IMS test","date":1700000000001}`, strings.Repeat("b", 64))
	if got := u.storeExternalWFCSMS(modem, identity, message); got != "stored" {
		t.Fatalf("store incoming SMS: %s", got)
	}
	var ring, rejected callNotice
	var sms externalMessage
	_ = u.externalState(func(s *externalCommunicationsState) bool {
		if len(s.Calls) != 1 || s.Calls[0].Type != 5 || len(s.Notices) != 2 || len(s.Messages) != 1 {
			t.Fatalf("invalid call lifecycle: calls=%d notices=%d SMS=%d", len(s.Calls), len(s.Notices), len(s.Messages))
		}
		ring, rejected, sms = s.Notices[0], s.Notices[1], s.Messages[0]
		return false
	})
	if !ring.IMS || !rejected.IMS || !rejected.Rejected || ring.Rejected {
		t.Fatalf("incorrect IMS call notice states")
	}
	if err := u.pushExternalCallNotice(t.Context(), ring); err == nil {
		t.Fatal("Bark failure must keep the call pending")
	}
	if err := u.pushExternalSMSNotice(t.Context(), sms); err != nil {
		t.Fatal(err)
	}
	status := u.externalBarkStatus()
	if status["callQueued"] != 2 || status["smsQueued"] != 0 || status["lastSMS"].(int64) == 0 || <-titles != "工作线路 新短信 · +15551234567" {
		t.Fatalf("SMS acknowledgement and call retry were not tracked independently: %+v", status)
	}
}

func TestExternalWFCUsesActiveNativeCellularUnderlay(t *testing.T) {
	const dump = `Active default network: 100
NetworkAgentInfo{network{101} InterfaceName: sipa_eth1 DnsAddresses: [ /192.0.2.2 ] Capabilities: IMS&TRUSTED Transports: CELLULAR }
NetworkAgentInfo{network{100} InterfaceName: sipa_eth0 DnsAddresses: [ /192.0.2.1 ] Transports: CELLULAR Capabilities: SUPL&INTERNET&VALIDATED LinkUpBandwidth>=3000 }
NetworkAgentInfo{network{104} InterfaceName: wlan0 DnsAddresses: [ /192.0.2.4 ] Transports: WIFI Capabilities: INTERNET&CAPTIVE_PORTAL }
`
	links := parseExternalWFCUnderlays(dump)
	if active := chooseExternalWFCUnderlay(links, "auto"); active.kind != "cellular" || active.iface != "sipa_eth0" || len(active.dns) != 1 {
		t.Fatal("auto must select the validated cellular link")
	}
	if wifi := chooseExternalWFCUnderlay(links, "wifi"); wifi.iface != "" {
		t.Fatal("explicit Wi-Fi must not fall through to cellular data")
	}
}

func TestExternalLocalRoutePreservesOtherTraffic(t *testing.T) {
	link := externalUSBLink{iface: "usb1", address: netip.MustParsePrefix("192.168.225.22/24"), gateway: netip.MustParseAddr("192.168.225.1")}
	commands := externalLocalCommands(link)
	last := commands[len(commands)-1]
	if got := strings.Join(last.start, " "); got != "-4 rule add pref 28950 iif lo fwmark 0x0/0x1ffff lookup 32499" {
		t.Fatalf("unexpected local-only rule: %s", got)
	}
	for _, command := range commands {
		if strings.Join(command.start[3:], " ") != strings.Join(command.stop[3:], " ") || command.stop[2] != "del" {
			t.Fatalf("route cannot be removed exactly: %+v", command)
		}
	}
	if !slices.ContainsFunc(commands, func(cmd relayCommand) bool {
		return strings.Join(cmd.start, " ") == "-4 route add throw 192.168.0.0/16 table 32499"
	}) {
		t.Fatal("local management addresses could use the expansion default route")
	}
}

func TestExternalUSBDetectsOnlyDJIModems(t *testing.T) {
	root := t.TempDir()
	write := func(files map[string]string) {
		t.Helper()
		for name, value := range files {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(value+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(map[string]string{
		"1-1/idVendor": "2ca3", "1-1/idProduct": "4006", "1-1/product": "Baiwang",
		"1-1/busnum": "1", "1-1/devnum": "14",
		"1-2/idVendor": "2ca3", "1-2/idProduct": "4009", "1-2/busnum": "1", "1-2/devnum": "15",
		"1-3/idVendor": "2c7c", "1-3/idProduct": "0125", "1-3/busnum": "1", "1-3/devnum": "16", "1-3/product": "EG25G-QDC507",
		"1-4/idVendor": "2c7c", "1-4/idProduct": "0125", "1-4/busnum": "1", "1-4/devnum": "17", "1-4/product": "EC25",
		"1-1/1-1:1.4/net/test-ecm/carrier": "1",
	})
	at := func(number int) {
		base := fmt.Sprintf("1-1/1-1:1.%d/", number)
		write(map[string]string{
			base + "bInterfaceClass": "ff", base + "bInterfaceSubClass": "00", base + "bInterfaceProtocol": "00",
			base + "bInterfaceNumber":   fmt.Sprintf("%02x", number),
			base + "ep_04/bmAttributes": "02", base + "ep_04/bEndpointAddress": "04",
			base + "ep_86/bmAttributes": "02", base + "ep_86/bEndpointAddress": "86",
			base + "ep_87/bmAttributes": "03", base + "ep_87/bEndpointAddress": "87",
		})
	}
	at(0)
	at(2)
	at(3)
	for path, driver := range map[string]string{
		"1-1/1-1:1.2/driver": "option",
		"1-1/1-1:1.4/driver": "cdc_ether",
	} {
		if err := os.Symlink("/sys/bus/usb/drivers/"+driver, filepath.Join(root, path)); err != nil {
			t.Fatal(err)
		}
	}
	devices, err := scanExternalUSB(root)
	if err != nil || len(devices) != 2 {
		t.Fatalf("devices = %+v, %v", devices, err)
	}
	device := devices[0]
	if alternate := devices[1]; alternate.id != "1-3/1/16" || alternate.usbID != djiAlternateUSBID {
		t.Fatalf("alternate QDC507 not identified: %+v", alternate)
	}
	if device.id != "1-1/1/14" || device.product != "Baiwang" || device.usbID != djiUSBID || !device.interfaceInUse ||
		!reflect.DeepEqual(device.ports, []externalUSBPort{{3, 0x86, 0x04}}) {
		t.Fatalf("unexpected identity or AT candidates: %+v", device)
	}
	if len(device.networks) != 1 || device.networks[0]["driver"] != "cdc_ether" || device.networks[0]["carrier"] != "1" {
		t.Fatalf("unexpected netdevs: %+v", device.networks)
	}
}

func TestExternalSMSMergesWithNativePagination(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 unavailable")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "sms.db")
	query := "CREATE TABLE sms (_id INTEGER PRIMARY KEY,date INTEGER,address TEXT,body TEXT,type INTEGER,read INTEGER,status INTEGER);" +
		"INSERT INTO sms VALUES (1,50,'123','native',1,0,-1),(2,10,'123','old native',1,0,-1);"
	if err := exec.Command(sqlite, path, query).Run(); err != nil {
		t.Fatal(err)
	}
	u := &webUI{app: &app{dir: dir, db: sms.DB{Tool: sqlite, Path: path}}}
	err = u.externalState(func(s *externalCommunicationsState) bool {
		s.Messages = append(s.Messages, externalMessage{Position: sms.Position{ID: s.nextID(), Date: 50}, Number: "456", Body: "external"})
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := u.consoleSMSList(object{"limit": 1, "filter": "unread"})
	if err != nil || page["records"].([]object)[0]["source"] != "external" || page["hasMore"] != true {
		t.Fatalf("first page: %v, %v", page, err)
	}
	next, err := u.consoleSMSList(object{"limit": 1, "filter": "unread", "cursor": page["cursor"]})
	if err != nil || next["records"].([]object)[0]["body"] != "native" || next["hasMore"] != true {
		t.Fatalf("second page: %v, %v", next, err)
	}
	for _, source := range []string{"internal", "external"} {
		view, err := u.consoleSMSList(object{"source": source})
		if err != nil {
			t.Fatal(err)
		}
		rows := view["records"].([]object)
		for _, row := range rows {
			if (row["source"] == "external") != (source == "external") {
				t.Fatalf("wrong source %s: %v", source, rows)
			}
		}
	}
	id := page["records"].([]object)[0]["id"].(int64)
	n, err := u.changeExternalMessages(sms.Position{Date: 50, ID: id}, "read", "")
	if err != nil || n != 1 || u.externalUnread() != 0 {
		t.Fatalf("external read: %d, %v", n, err)
	}
}

func TestCommunicationDevicesRetainsOfflineHistory(t *testing.T) {
	u := &webUI{app: &app{dir: t.TempDir()}}
	if err := u.externalState(func(s *externalCommunicationsState) bool {
		s.Messages = []externalMessage{
			{Device: "sms-only", DeviceName: "短信设备 · 1-1"},
			{Device: "shared", DeviceName: "共用设备 · 1-2"},
			{Device: "deleted", DeviceName: "已删除设备", Hidden: true},
		}
		s.Calls = []callHistoryEntry{
			{Source: "external", Device: "call-only", DeviceName: "通话设备 · 1-3"},
			{Source: "external", Device: "shared", DeviceName: "共用设备 · 1-2"},
			{Source: "internal", Device: "primary"},
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	result, err := u.communicationDevices()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, device := range result["devices"].([]object) {
		if device["online"] != true {
			got[stockText(device, "id")] = stockText(device, "name")
		}
	}
	if len(got) != 3 || got["sms-only"] != "短信设备" || got["call-only"] != "通话设备" || got["shared"] != "共用设备" {
		t.Fatalf("unexpected offline devices: %v", got)
	}
}

func TestExternalCallQueuesRingAndMissedAndKeepsLine(t *testing.T) {
	u := &webUI{app: &app{dir: t.TempDir()}}
	config := settings{Key: "fixture"}
	if err := u.observeExternalCalls("usb", "first", "QDC507", "sim", modemVoiceCall{state: "incoming", number: "123", incoming: true}, config); err != nil {
		t.Fatal(err)
	}
	tasks, _ := u.externalCallSnapshot("first")
	if len(tasks) != 1 || tasks[0].State != "incoming" || tasks[0].Source != "external" {
		t.Fatalf("tasks: %+v", tasks)
	}
	if err := u.observeExternalCalls("usb", "first", "QDC507", "sim", modemVoiceCall{state: "incoming", number: "123", incoming: true}, config); err != nil {
		t.Fatal(err)
	}
	if err := u.observeExternalCalls("usb2", "second", "QDC507", "sim2", modemVoiceCall{state: "dialing", number: "456"}, config); err != nil {
		t.Fatal(err)
	}
	err := u.externalState(func(s *externalCommunicationsState) bool {
		if len(s.Notices) != 1 || !s.Notices[0].External || s.Notices[0].Missed {
			t.Fatalf("notices: %+v", s.Notices)
		}
		task := s.ActiveByDevice["usb"]
		task.MissingAt = 1
		s.ActiveByDevice["usb"] = task
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := u.observeExternalCalls("usb", "first", "QDC507", "sim", modemVoiceCall{state: "idle"}, config); err != nil {
		t.Fatal(err)
	}
	_ = u.externalState(func(s *externalCommunicationsState) bool {
		if len(s.Calls) != 1 || s.Calls[0].Type != 3 || s.Calls[0].Source != "external" ||
			len(s.Notices) != 2 || !s.Notices[1].Missed || s.ActiveByDevice["usb2"].Number != "456" {
			t.Fatalf("ended call: %+v", s)
		}
		return false
	})
}

func TestExternalCallSourceMatchesSMS(t *testing.T) {
	u := &webUI{app: &app{dir: t.TempDir()}}
	const customName = "备用 · 港澳"
	const modem = "1-1/1/5"
	identity := object{"imei": "123456789012345"}
	key := externalKey(stockText(identity, "imei"))
	if err := u.saveExternalChoice(identity, "name", customName); err != nil {
		t.Fatal(err)
	}
	if err := u.externalState(func(s *externalCommunicationsState) bool {
		s.Calls = append(s.Calls,
			callHistoryEntry{At: 1, Source: "external", Device: "other", DeviceName: "QDC507 · 1-2"},
			callHistoryEntry{At: 2, Source: "external", Device: key, DeviceName: "QDC507 · 1-1"})
		s.ActiveByDevice[modem] = externalCall{DeviceKey: key, callTask: callTask{Source: "external", Device: modem, DeviceName: "QDC507 · 1-1"}}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	data, err := u.externalCallHistory(t.Context(), object{"source": "external"})
	if err != nil {
		t.Fatal(err)
	}
	rows := data["calls"].([]callHistoryEntry)
	if len(rows) != 2 || rows[0].DeviceName != customName || rows[0].Device != key || rows[1].DeviceName != "QDC507" {
		t.Fatalf("history: %+v", rows)
	}
	tasks, _ := u.externalCallSnapshot(modem)
	if len(tasks) != 1 || tasks[0].DeviceName != customName || tasks[0].Device != modem {
		t.Fatalf("tasks: %+v", tasks)
	}
}

func TestExternalMultipartMigrationAndCompletion(t *testing.T) {
	original := strings.Repeat("甲乙丙丁，", 30)
	parts, err := externalSMS.Encode([]byte(original), externalSMS.From("+8613800000000"), externalSMS.WithTemplate(tpdu.TPDU{
		SCTS: tpdu.Timestamp{Time: time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)},
	}), externalSMS.AsDeliver)
	if err != nil || len(parts) != 3 {
		t.Fatalf("parts %d: %v", len(parts), err)
	}
	reply := func(part int) string {
		raw, err := parts[part].MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("+CMGL: %d,0,,%d\n00%s\n", part+1, len(raw), hex.EncodeToString(raw))
	}
	rows := externalSMSRows(reply(2) + reply(1))
	cfg := settings{Enabled: true, Key: "test"}
	now := time.Date(2026, 12, 5, 7, 0, 1, 0, time.UTC).UnixMilli()
	store := externalCommunicationsState{}
	incomplete := assembleExternalSMS(rows, "fixture")
	if _, changed := store.importExternalSMS(incomplete, "key", "扩展设备", "sim", cfg, now); changed {
		t.Fatal("new incomplete SMS must wait for its remaining part")
	}
	for _, row := range rows {
		store.Messages = append(store.Messages, externalMessage{Position: sms.Position{ID: store.nextID(), Date: now},
			Key: externalKey("fixture:" + stockText(row, "fingerprint")), Body: stockText(row, "body"), Read: true})
	}
	if _, changed := store.importExternalSMS(incomplete, "key", "扩展设备", "sim", cfg, now); !changed ||
		!store.Messages[0].Incomplete || !strings.Contains(store.Messages[0].Body, "缺少第 1 段") || !store.Messages[1].Hidden {
		t.Fatalf("legacy migration: %+v", store.Messages)
	}
	complete := assembleExternalSMS(externalSMSRows(reply(1)+reply(2)+reply(0)), "fixture")
	if _, changed := store.importExternalSMS(complete, "key", "扩展设备", "sim", cfg, now); !changed ||
		store.Messages[0].Body != original || store.Messages[0].Incomplete || store.Messages[0].Notify || len(store.Messages) != 2 {
		t.Fatalf("complete upgrade: %+v", store.Messages)
	}
	if _, changed := store.importExternalSMS(complete, "key", "扩展设备", "sim", cfg, now); changed {
		t.Fatal("polling imported a duplicate")
	}
}

func TestExternalInboxDrainsOnlyAfterHostSave(t *testing.T) {
	dir := t.TempDir()
	u := &webUI{app: &app{dir: dir}}
	parts, err := externalSMS.Encode([]byte("测试归档"), externalSMS.From("+8613800000000"),
		externalSMS.WithTemplate(tpdu.TPDU{SCTS: tpdu.Timestamp{Time: time.Now()}}), externalSMS.AsDeliver)
	if err != nil || len(parts) != 1 {
		t.Fatalf("PDU: %v", err)
	}
	pdu, err := parts[0].MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	readStore, receiveStore := "SM", "SM"
	have, deleted := true, 0
	send := func(_ context.Context, command string) (string, error) {
		switch command {
		case "AT+CPMS?":
			return fmt.Sprintf(`+CPMS: "%s",0,50,"%s",0,50,"%s",0,50`, readStore, receiveStore, receiveStore), nil
		case `AT+CPMS="ME","ME","ME"`:
			readStore, receiveStore = "ME", "ME"
			return "+CPMS: 0,50,0,50,0,50", nil
		case `AT+CPMS="SM","ME","ME"`:
			readStore = "SM"
			used := 0
			if have {
				used = 1
			}
			return fmt.Sprintf("+CPMS: %d,50,0,50,0,50", used), nil
		case "AT+CMGF?":
			return "+CMGF: 0", nil
		case "AT+CGSN":
			return "123456789012345", nil
		case "AT+QCCID":
			return "+QCCID: 898600000000F000001", nil
		case "AT+CMGL=4":
			if readStore != "SM" || receiveStore != "ME" {
				t.Fatal("SIM migration changed reception routing")
			}
			return fmt.Sprintf("+CMGL: 4,0,,%d\n00%s\n", len(pdu), hex.EncodeToString(pdu)), nil
		case "AT+CMGD=4,0":
			var state externalCommunicationsState
			if err := statefile.ReadJSON(filepath.Join(dir, "external-communications.json"), &state); err != nil ||
				len(state.Messages) != 1 || state.Messages[0].Body != "测试归档" {
				t.Fatalf("modem deleted before archival: %v", err)
			}
			deleted++
			have = false
			return "OK", nil
		default:
			t.Fatalf("unexpected AT command: %s", command)
			return "", nil
		}
	}
	modem := externalUSBModem{id: "1-1/1/4"}
	var last time.Time
	broken := &webUI{app: &app{dir: filepath.Join(dir, "missing")}}
	if err := broken.collectExternalSMS(t.Context(), modem, send, settings{}, &last); err == nil || deleted != 0 || readStore != "ME" {
		t.Fatalf("failed save deleted SMS or changed reception: %d, %s, %v", deleted, readStore, err)
	}
	if err := u.collectExternalSMS(t.Context(), modem, send, settings{}, &last); err != nil || deleted != 1 || readStore != "ME" {
		t.Fatalf("confirmed migration: %d, %s, %v", deleted, readStore, err)
	}
}

func TestExternalInboxStagesLongSMSAcrossPolls(t *testing.T) {
	original := strings.Repeat("扩展短信，", 25)
	parts, err := externalSMS.Encode([]byte(original), externalSMS.From("+8613800000000"),
		externalSMS.WithTemplate(tpdu.TPDU{SCTS: tpdu.Timestamp{Time: time.Now()}}), externalSMS.AsDeliver)
	if err != nil || len(parts) != 2 {
		t.Fatalf("parts %d: %v", len(parts), err)
	}
	row := func(i int) []object {
		raw, err := parts[i].MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return externalSMSRows(fmt.Sprintf("+CMGL: %d,0,,%d\n00%s\n", i+1, len(raw), hex.EncodeToString(raw)))
	}
	path := filepath.Join(t.TempDir(), "sms-state.json")
	first := externalCommunicationsState{}
	if purge, changed := first.storeExternalInbox(row(1), "extension", "扩展设备", "SIM", settings{}, time.Now().UnixMilli()); !changed || !reflect.DeepEqual(purge, []int{2}) || len(first.Messages) != 0 || len(first.Fragments) != 1 {
		t.Fatalf("part not staged: %v %+v", purge, first)
	}
	if err := statefile.SaveJSON(path, first); err != nil {
		t.Fatal(err)
	}
	var next externalCommunicationsState
	if err := statefile.ReadJSON(path, &next); err != nil {
		t.Fatal(err)
	}
	cfg := settings{Enabled: true, Key: "test"}
	if purge, changed := next.storeExternalInbox(row(0), "extension", "扩展设备", "SIM", cfg, time.Now().UnixMilli()); !changed || !reflect.DeepEqual(purge, []int{1}) || len(next.Messages) != 1 ||
		next.Messages[0].Body != original || !next.Messages[0].Notify || len(next.Fragments) != 0 {
		t.Fatalf("multipart not assembled after restart: %v %+v", purge, next)
	}
}

func TestSelectMultipleExternalModemsExplicitly(t *testing.T) {
	u := &webUI{}
	devices := []externalUSBModem{{id: "1-1.1/1/4"}, {id: "1-1.2/1/7"}}
	if _, err := u.pickExternalModem(devices, ""); err == nil {
		t.Fatal("ambiguous selection succeeded")
	}
	if actual, err := u.pickExternalModem(devices, devices[1].id); err != nil || actual.id != devices[1].id {
		t.Fatalf("selected %v, %v", actual, err)
	}
	u.rememberExternalReadings(devices[0].id, object{"imei": "first"})
	u.rememberExternalReadings(devices[1].id, object{"imei": "second"})
	if actual, err := u.pickExternalModem(devices, externalKey("first")); err != nil || actual.id != devices[0].id {
		t.Fatalf("stable selection %v, %v", actual, err)
	}
	unlock, ok := u.lockExternalAT(t.Context(), devices[0], 0)
	if !ok {
		t.Fatal("first lock failed")
	}
	defer unlock()
	unlockSecond, ok := u.lockExternalAT(t.Context(), devices[1], 0)
	if !ok {
		t.Fatal("first device blocked second")
	}
	unlockSecond()
}

func TestQueryExternalModemUsesReadOnlyCommands(t *testing.T) {
	fixture := externalUSBModem{id: "1-1/1/14", ports: []externalUSBPort{{number: 2}, {number: 3}}}
	replies := map[string]string{
		"AT":                      "OK",
		"AT+CIMI":                 "460001234567890",
		"AT+CGMR":                 "AT+CGMR\r\nTEST-REV\r\nOK",
		"ATI":                     "ATI\nQDC507\nRevision: TEST\nOK",
		"AT+CPIN?":                "+CPIN: READY\r\n",
		"AT+CEREG?":               "+CEREG: 2,5",
		"AT+COPS?":                `+COPS: 0,0,"Test Carrier",7`,
		`AT+QCFG="usbnet"`:        `+QCFG: "usbnet",0`,
		"AT+CSQ":                  "+CSQ: 23,99",
		"AT+CGDCONT?":             "+CGDCONT: 1,\"IP\",\"test\"\n+CGDCONT: 2,\"IPV6\",\"test\"",
		"AT+QNWINFO":              `+QNWINFO: "FDD LTE","46000","LTE BAND 3",1300`,
		"AT+CFUN?":                "+CFUN: 1",
		`AT+QCFG="nwscanmode"`:    `+QCFG: "nwscanmode",3`,
		`AT+QCFG="roamservice"`:   `+QCFG: "roamservice",255`,
		"AT+CGACT?":               "+CGACT: 1,1",
		"AT+CPMS?":                `+CPMS: "SM",0,50,"SM",0,50,"SM",0,50`,
		"AT+CLCC":                 "+CLCC: 1,0,0,1,0\n+CLCC: 2,1,4,0,0",
		"AT+QCCID":                "+QCCID: 898600000000F000000F",
		"AT+CGSN":                 "123456789012345",
		"AT+CNUM":                 `+CNUM: "","+8613800000000",145`,
		`AT+QCFG="band"`:          `+QCFG: "band",0x0,0x4,0x0`,
		`AT+QNWLOCK="common/4g"`:  `+QNWLOCK: "common/4g",1,1300,11`,
		`AT+QENG="servingcell"`:   `+QENG: "servingcell","NOCONN","LTE","FDD",460,00,ABC,11,1300,3,5,5,120A,-87,-8,-60,19,30`,
		`AT+QENG="neighbourcell"`: `+QENG: "neighbourcell intra","LTE",1200,44,-12,-98,-70,8,15`,
	}
	var closed, calls int
	open := func(_ externalUSBModem, port externalUSBPort) (func(), func(context.Context, string) (string, error), error) {
		return func() { closed++ }, func(_ context.Context, command string) (string, error) {
			calls++
			if port.number == 2 {
				return "", context.DeadlineExceeded
			}
			if reply, exists := replies[command]; exists {
				return reply, nil
			}
			t.Fatalf("unexpected AT command %q", command)
			return "", nil
		}, nil
	}
	result, err := queryExternalModem(t.Context(), fixture, open)
	if err != nil || result["device"] != fixture.id || result["atInterface"] != uint8(3) ||
		result["identity"] != "QDC507 · Revision: TEST" || result["sim"] != "READY" || result["registration"] != "5" ||
		result["imsi"] != "460001234567890" || result["firmware"] != "TEST-REV" || result["operatorName"] != "中国移动" || result["operator"] != "Test Carrier" || result["signalDbm"] != -67 || !reflect.DeepEqual(result["apns"], []string{"test"}) ||
		result["networkMode"] != "QMI" || result["pdpActive"] != true || result["scanMode"] != "3" ||
		result["primaryAPN"] != "test" || result["band"] != "LTE BAND 3" ||
		result["imei"] != "123456789012345" || result["iccid"] != "898600000000F000000" || result["cellLock"] != "1300:11" ||
		result["cell"].(object)["rsrp"] != "-87" || result["phone"] != "+8613800000000" ||
		!reflect.DeepEqual(result["calls"], []object{{"id": "2", "direction": "1", "state": "4"}}) ||
		calls != len(replies)+1 || closed != 2 {
		t.Fatalf("AT query = %v, %v, calls=%d closed=%d", result, err, calls, closed)
	}
}

func TestExternalSettingsArePerModuleAndSIM(t *testing.T) {
	app := &app{dir: t.TempDir()}
	u := &webUI{app: app}
	a := object{"imei": "123456789012345", "iccid": "8986000000000000000"}
	b := object{"imei": "123456789012345", "iccid": "8986000000000000001"}
	for _, setting := range [][2]string{{"radio", "1"}, {"data-allow", "1"}, {"roaming", "1"}, {"auto-share", "1"}, {"call-answer", "1"}, {"call-reject", "1"}} {
		if err := u.saveExternalChoice(a, setting[0], setting[1]); err != nil {
			t.Fatal(err)
		}
	}
	restarted := &webUI{app: app}
	first, second := restarted.externalSavedValues(a), restarted.externalSavedValues(b)
	if first["data-allow"] != "1" || first["auto-link"] != "1" || first["auto-share"] != "1" ||
		first["call-answer"] != "0" || first["call-reject"] != "1" || second["data-allow"] != "" ||
		second["roaming"] != "" || second["radio"] != "1" {
		t.Fatalf("persisted module/SIM separation: %v / %v", first, second)
	}
	restarted.rememberExternalReadings("usb1", object{"imei": "123456789012345", "iccid": "a", "eids": []string{"one"}})
	info := restarted.rememberExternalReadings("usb1", object{"signalDbm": -70, "partial": true})
	if info["imei"] == nil || info["eids"] == nil {
		t.Fatalf("partial polling lost identity: %v", info)
	}
	info = restarted.rememberExternalReadings("usb1", object{"imei": "123456789012345", "iccid": "b"})
	if info["eids"] != nil {
		t.Fatalf("SIM change leaked old EID: %v", info)
	}
}

func TestManageExternalAPNRequiresDisconnectedProfile(t *testing.T) {
	current, active := "before", "1"
	var writes int
	send := func(_ context.Context, command string) (string, error) {
		switch command {
		case "AT+CGDCONT?":
			return `+CGDCONT: 1,"IPV4V6","` + current + `"`, nil
		case "AT+CGACT?":
			return "+CGACT: 1," + active, nil
		case `AT+CGDCONT=1,"IPV4V6","internet"`:
			current = "internet"
			writes++
			return "OK", nil
		default:
			t.Fatalf("unexpected command %q", command)
			return "", nil
		}
	}
	if _, err := manageExternalModem(t.Context(), send, object{"action": "apn", "value": "internet"}); err == nil || writes != 0 {
		t.Fatalf("active APN write = %d, %v", writes, err)
	}
	active = "0"
	if _, err := manageExternalModem(t.Context(), send, object{"action": "apn", "value": "internet"}); err != nil || writes != 1 {
		t.Fatalf("inactive APN write = %d, %v", writes, err)
	}
}

func TestExternalAPNChoicesAreScopedToSIM(t *testing.T) {
	const imei, first, second = "123456789012345", "89442000000000000001", "89443000000000000002"
	state := t.TempDir()
	ui := &webUI{app: &app{dir: state}}
	line := object{"imei": imei, "iccid": first}
	next := object{"imei": imei, "iccid": second}
	// The older file shape kept only the currently selected APN.
	config := map[string]externalModuleConfig{externalKey(imei): {
		SIMs: map[string]map[string]string{externalKey(first): {"apn": "legacy.example"}},
	}}
	if err := statefile.SaveJSON(filepath.Join(state, "external-modules.json"), config); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"a.example", "a.example", "b.example"} {
		if err := ui.saveExternalChoice(line, "apn-add", value); err != nil {
			t.Fatal(err)
		}
	}
	if err := ui.saveExternalChoice(line, "apn-remove", "legacy.example"); err == nil {
		t.Fatal("deleting the active APN should require selecting a replacement first")
	}
	if err := ui.saveExternalChoice(line, "apn", "b.example"); err != nil {
		t.Fatal(err)
	}
	if err := ui.saveExternalChoice(line, "apn-remove", "a.example"); err != nil {
		t.Fatal(err)
	}
	if err := ui.saveExternalChoice(next, "apn-add", "other.example"); err != nil {
		t.Fatal(err)
	}
	reloaded := &webUI{app: &app{dir: state}}
	saved, choices := reloaded.externalSavedConfig(line)
	if saved["apn"] != "b.example" || !slices.Equal(choices, []string{"legacy.example", "b.example"}) {
		t.Fatalf("legacy and newly selected APNs were not preserved: %v, %v", saved, choices)
	}
	saved, choices = reloaded.externalSavedConfig(next)
	if saved["apn"] != "" || !slices.Equal(choices, []string{"other.example"}) {
		t.Fatalf("APN settings leaked to the other SIM: %v, %v", saved, choices)
	}
}

func TestExternalAPNProfilePersistsWithoutExposingPassword(t *testing.T) {
	ui := &webUI{app: &app{dir: t.TempDir()}}
	sim := object{"imei": "123456789012345", "iccid": "89442000000000000001"}
	profile, err := parseExternalAPNProfile(object{
		"apnname": "test profile", "apn_agent": "proxy.example", "apn_port": "8080",
		"apn_authentication": "1", "apn_user": "sample", "apn_pw": "fixture-only", "apn_protocol": "IP",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ui.saveExternalChoiceWithAPN(sim, "apn-add", "internet", &profile); err != nil {
		t.Fatal(err)
	}
	_, choices, profiles := ui.externalAPNConfig(sim)
	if !slices.Equal(choices, []string{"internet"}) || profiles["internet"] != profile {
		t.Fatal("custom profile was not restored")
	}
	visible := publicExternalAPNProfiles(profiles)["internet"]
	if visible.Password != "" || visible.Server != profile.Server || profiles["internet"].Password != profile.Password {
		t.Fatal("APN response did not redact password safely")
	}
	if _, err := parseExternalAPNProfile(object{"apn_authentication": "1", "apn_pw": "invalid\""}); err == nil {
		t.Fatal("invalid AT argument accepted")
	}
	if err := ui.saveExternalChoice(sim, "apn-remove", "internet"); err != nil {
		t.Fatal(err)
	}
	_, choices, profiles = ui.externalAPNConfig(sim)
	if len(choices) != 0 || len(profiles) != 0 {
		t.Fatal("removed APN left stored credentials")
	}
}

func TestExternalAPNChangesAuthenticationAndRollsBackOnRejection(t *testing.T) {
	pdp, apn := "IPV4V6", "before"
	auth := `+CGAUTH: 1,0`
	fail := true
	send := func(_ context.Context, command string) (string, error) {
		switch command {
		case "AT+CGDCONT?":
			return fmt.Sprintf(`+CGDCONT: 1,"%s","%s"`, pdp, apn), nil
		case "AT+CGACT?":
			return "+CGACT: 1,0", nil
		case "AT+CGAUTH?":
			return auth, nil
		case `AT+CGDCONT=1,"IP","internet"`:
			pdp, apn = "IP", "internet"
		case `AT+CGDCONT=1,"IPV4V6","before"`:
			pdp, apn = "IPV4V6", "before"
		case `AT+CGAUTH=1,1,"sample","fixture-only"`:
			if fail {
				return "", errExternalATRejected
			}
			auth = `+CGAUTH: 1,1,"sample","fixture-only"`
		case "AT+CGAUTH=1,0":
			auth = "+CGAUTH: 1,0"
		default:
			t.Fatal("unexpected APN write")
		}
		return "OK", nil
	}
	request := object{"value": "internet",
		"apnProfile": externalAPNProfile{Auth: "1", User: "sample", Password: "fixture-only", Protocol: "IP"}}
	if _, err := setExternalAPN(t.Context(), send, request); err == nil || pdp != "IPV4V6" || apn != "before" || auth != "+CGAUTH: 1,0" {
		t.Fatal("APN or authentication was not rolled back")
	}
	fail = false
	if _, err := setExternalAPN(t.Context(), send, request); err != nil || pdp != "IP" || apn != "internet" ||
		auth != `+CGAUTH: 1,1,"sample","fixture-only"` {
		t.Fatalf("modem did not verify the new APN: %v", err)
	}
}

func TestExternalAPNReadExposesAllContexts(t *testing.T) {
	data := object{}
	addExternalATReading(data, "AT+CGDCONT?", `+CGDCONT: 2,"IPV4V6","ims","0.0.0.0",0,0
+CGDCONT: 1,"IP","internet","0.0.0.0",0,0
+CGDCONT: 3,"IPV6","","0.0.0.0",0,0
OK`)
	want := []object{
		{"cid": 2, "protocol": "IPV4V6", "apn": "ims"},
		{"cid": 1, "protocol": "IP", "apn": "internet"},
		{"cid": 3, "protocol": "IPV6", "apn": ""},
	}
	if data["primaryAPN"] != "internet" || data["apnType"] != "IP" || !reflect.DeepEqual(data["apnContexts"], want) {
		t.Fatalf("unexpected modem APN data: %v", data)
	}
}

func TestExternalMobileDataSwitchUsesCurrentSIMAPN(t *testing.T) {
	const imei, first, second = "123456789012345", "89442000000000000001", "89443000000000000002"
	ui := &webUI{app: &app{dir: t.TempDir()}}
	iccid, apn, active := first, "three.co.uk", true
	var writes []string
	send := func(_ context.Context, command string) (string, error) {
		switch command {
		case "AT+CGSN":
			return imei + "\nOK", nil
		case "AT+QCCID":
			return "+QCCID: " + iccid + "\nOK", nil
		case "AT+CGDCONT?":
			return `+CGDCONT: 1,"IPV4V6","` + apn + `"`, nil
		case "AT+CGACT?":
			return fmt.Sprintf("+CGACT: 1,%d", map[bool]int{false: 0, true: 1}[active]), nil
		case "AT+CGACT=0,1", "AT+CGACT=1,1":
			writes = append(writes, command)
			active = command == "AT+CGACT=1,1"
		case `AT+CGDCONT=1,"IPV4V6",""`:
			if active {
				t.Fatal("attempted to change APN with data active")
			}
			writes = append(writes, command)
			apn = ""
		case `AT+CGDCONT=1,"IPV4V6","three.co.uk"`:
			if active {
				t.Fatal("attempted to restore APN with data active")
			}
			writes = append(writes, command)
			apn = "three.co.uk"
		default:
			t.Fatalf("unexpected command %q", command)
		}
		return "OK", nil
	}
	firstLine := object{"imei": imei, "iccid": first}
	if err := ui.saveExternalChoice(firstLine, "apn", "three.co.uk"); err != nil {
		t.Fatal(err)
	}
	setData := func(value string) object {
		t.Helper()
		result, err := ui.applyExternalChoice(t.Context(), "1-1", send, object{"action": "data-allow", "value": value})
		if err != nil || result["saved"] != true || result["pdpActive"] != (value == "1") {
			t.Fatalf("mobile data %s: %v, %v", value, result, err)
		}
		return result
	}
	setData("0")
	iccid = second
	secondLine := object{"imei": imei, "iccid": second}
	if err := ui.restoreExternalMobileData(t.Context(), "1-1", send, ui.externalSavedValues(secondLine), true, false, externalAPNProfile{}); err != nil || active || apn != "" {
		t.Fatalf("new SIM inherited old APN or enabled data: apn=%q active=%v err=%v", apn, active, err)
	}
	setData("1")
	setData("0")
	iccid = first
	setData("1")
	if apn != "three.co.uk" || ui.externalSavedValues(secondLine)["data-allow"] != "0" ||
		!slices.Equal(writes, []string{"AT+CGACT=0,1", `AT+CGDCONT=1,"IPV4V6",""`, "AT+CGACT=1,1", "AT+CGACT=0,1",
			`AT+CGDCONT=1,"IPV4V6","three.co.uk"`, "AT+CGACT=1,1"}) {
		t.Fatalf("incorrect APN or data transition: %q %v", apn, writes)
	}
}

func TestExternalProfileAPNRestoreWithPersistentBearer(t *testing.T) {
	ui := &webUI{}
	apn, bearer, radio := "previous.example", true, true
	var changes []string
	send := func(_ context.Context, command string) (string, error) {
		switch command {
		case "AT+CGDCONT?":
			return `+CGDCONT: 1,"IPV4V6","` + apn + `"`, nil
		case "AT+CGACT?":
			if bearer {
				return "+CGACT: 1,1", nil
			}
			return "+CGACT: 1,0", nil
		case "AT+CGACT=0,1":
			return "ERROR", errExternalATRejected
		case "AT+CFUN?":
			return "+CFUN: 1", nil
		case "AT+CLCC":
			return "OK", nil
		case "AT+CFUN=4":
			radio, bearer = false, false
		case `AT+CGDCONT=1,"IPV4V6",""`:
			if radio || bearer {
				t.Fatal("APN write attempted while old bearer is active")
			}
			apn = ""
		case "AT+CFUN=1":
			radio = true
		default:
			t.Fatalf("unexpected command %q", command)
		}
		changes = append(changes, command)
		return "OK", nil
	}
	if err := ui.restoreExternalMobileData(t.Context(), "1-1", send, nil, true, true, externalAPNProfile{}); err != nil {
		t.Fatal(err)
	}
	if !radio || bearer || apn != "" || !slices.Equal(changes, []string{"AT+CFUN=4", `AT+CGDCONT=1,"IPV4V6",""`, "AT+CFUN=1"}) {
		t.Fatalf("APN=%q bearer=%v radio=%v writes=%v", apn, bearer, radio, changes)
	}
}

func TestExternalMobileDataReportsUnchangedBearer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	send := func(_ context.Context, command string) (string, error) {
		switch command {
		case "AT+CGACT?":
			return "+CGACT: 1,1", nil
		case "AT+CGACT=0,1":
			return "OK", nil
		default:
			t.Fatalf("unexpected command %q", command)
			return "", nil
		}
	}
	if _, err := setExternalDataSession(ctx, send, false); err == nil {
		t.Fatal("a successful command with an active bearer was treated as disabled")
	}
}

func TestExternalSMSListPreservesUnreadWithLegacyFirmware(t *testing.T) {
	parts, err := externalSMS.Encode([]byte("内容"), externalSMS.To("+8613800000000"))
	if err != nil || len(parts) != 1 {
		t.Fatalf("encode: %v, %v", parts, err)
	}
	raw, err := parts[0].MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	sent := fmt.Sprintf("+CMGL: 1,3,,%d\n00%s\nOK", len(raw), hex.EncodeToString(raw))
	send := func(_ context.Context, command string) (string, error) {
		switch command {
		case "AT+CMGF?":
			return "+CMGF: 0\nOK", nil
		case "AT+CMGL=4,1":
			return "", errExternalATRejected
		case "AT+CMGL=1", "AT+CMGL=2":
			return "OK", nil
		case "AT+CMGL=3":
			return sent, nil
		default:
			t.Fatalf("unexpected command %q", command)
			return "", nil
		}
	}
	result, err := manageExternalSMS(t.Context(), send, object{"action": "sms-list"})
	if err != nil || result["manualUnread"] != true {
		t.Fatalf("SMS result %v, %v", result, err)
	}
	rows := result["messages"].([]object)
	if len(rows) != 1 || rows[0]["body"] != "内容" || rows[0]["number"] != "+8613800000000" || rows[0]["unread"] != false {
		t.Fatalf("decoded rows %v", rows)
	}
}

func TestSIMRegistrationDiagnostics(t *testing.T) {
	info := object{}
	addExternalATReading(info, "AT+CEREG?", `+CEREG: 3,3,"1100","A001",7,0,13`)
	if info["registrationError"] != "CEREG 原因类型 0 · 拒绝码 13" {
		t.Fatal(info)
	}
	addExternalATReading(info, "AT+CEREG?", `+CEREG: 3,1`)
	if info["registrationError"] != "" {
		t.Fatal("old cause persisted", info)
	}
	addExternalATReading(info, "AT+CEREG?", `+CEREG: 2,3`)
	finishSIMReadings(t.Context(), func(_ context.Context, cmd string) (string, error) {
		if cmd != "AT+CEER" {
			t.Fatal(cmd)
		}
		return "+CEER: PLMN not allowed", nil
	}, info)
	if !strings.Contains(stockText(info, "registrationError"), "PLMN not allowed") {
		t.Fatal(info)
	}
	dump := "last known state:\nPhone Id=0\nmServiceState=NetworkRegistrationInfo{ domain=PS transportType=WLAN registrationState=DENIED rejectCause=15 } NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=DENIED rejectCause=11 }\nPhone Id=1\nmServiceState=NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=HOME rejectCause=0 }\nlocal logs:"
	if got := stockText(parseRegistry(dump, "0"), "registrationError"); !strings.Contains(got, "11") || strings.Contains(got, "15") {
		t.Fatal(got)
	}
	if parseRegistry(dump, "1")["registrationError"] != nil {
		t.Fatal("wrong slot")
	}
	if parseSIMIMSI("AT+CIMI\n+CME ERROR: 10") != "" || servingOperator("46001", "China Mobile") != "中国联通" || servingOperator("", "CHN-CT") != "中国电信" {
		t.Fatal("wrong identity")
	}
}

func TestExternalRegistrationDiagnosisRespectsSupportedModes(t *testing.T) {
	count := 0
	result, err := diagnoseExternalRegistration(t.Context(), func(_ context.Context, command string) (string, error) {
		switch command {
		case "AT+CEREG?":
			count++
			if count == 1 {
				return "+CEREG: 0,2", nil
			}
			return "+CEREG: 0,5", nil
		case "AT+CEREG=?":
			return "+CEREG: (0-2,4)", nil
		case "AT+CGAUTH?":
			return `+CGAUTH: 1,1,"fixture-user","fixture-password"`, nil
		case "AT+CEER":
			return "+CEER: 6,259", nil
		case "AT+COPS?", "AT+QNWINFO", "AT+CGATT?":
			return "OK", nil
		default:
			t.Fatalf("unexpected command %q", command)
			return "", nil
		}
	})
	if err != nil || result["registration"] != "5" || result["apnAuthMode"] != "1" ||
		result["lastError"] != "6,259 · LTE 附着失败（基带本地原因）" || strings.Contains(fmt.Sprint(result), "fixture-password") {
		t.Fatalf("unexpected diagnostic result: %v, %v", result, err)
	}
}

func TestExternalRadioSampleOnlyReadsDynamicFields(t *testing.T) {
	var commands []string
	status, err := readExternalRadioSample(t.Context(), func(_ context.Context, command string) (string, error) {
		commands = append(commands, command)
		switch command {
		case "AT+CPIN?":
			return "+CPIN: READY\r\nOK", nil
		case "AT+CSQ":
			return "+CSQ: 18,99\r\nOK", nil
		default:
			return "", errExternalATRejected
		}
	})
	if err != nil || status["sim"] != "READY" || status["signalDbm"] != -77 {
		t.Fatalf("dynamic fields were not parsed: %v, %v", status, err)
	}
	want := []string{"AT+CPIN?", "AT+CEREG?", "AT+QNWINFO", "AT+COPS?", "AT+CSQ",
		`AT+QENG="servingcell"`, `AT+QENG="neighbourcell"`}
	if !slices.Equal(commands, want) {
		t.Fatalf("status sampling requested other data: %v", commands)
	}
}
