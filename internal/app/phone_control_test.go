package app

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestZTEHangupConfirmsIdleAfterModemAction(t *testing.T) {
	parcel := func(answer string) []byte {
		var b strings.Builder
		fmt.Fprintf(&b, "Result: Parcel(00000000 %08x", len(answer))
		if len(answer)%2 != 0 {
			answer += "\x00"
		}
		for index := 0; index < len(answer); index += 2 {
			fmt.Fprintf(&b, " %08x", uint32(answer[index])|uint32(answer[index+1])<<16)
		}
		b.WriteByte(')')
		return []byte(b.String())
	}
	active, hangups := true, 0
	ui := webUI{stock: stockAPI{zte: &zteAPI{}}, command: func(_ context.Context, cmd string, args ...string) ([]byte, error) {
		if cmd == "/system/bin/dumpsys" && args[len(args)-1] == "telecom" {
			return []byte("CallsManager:\n  mCalls:\n  mCallAudioManager:\n"), nil
		}
		if cmd == "/system/bin/dumpsys" && !active {
			return []byte("last known state:\nPhone Id=0\nmCallState=0\nmPreciseCallState=Ringing call state: 0, Foreground call state: 8, Background call state: 0\nlocal logs:\n"), nil
		}
		if cmd == "/system/bin/service" {
			switch args[len(args)-1] {
			case "sendAt 0 AT+CLCC":
				if active {
					return parcel("+CLCC: 1,0,0,0,0\r\nOK"), nil
				}
				return parcel("OK"), nil
			case "sendAt 0 ATH":
				active, hangups = false, hangups+1
				return parcel("OK"), nil
			}
		}
		return nil, fmt.Errorf("unexpected call command: %s %v", cmd, args)
	}}
	result, err := ui.hangUpZTEPhone(t.Context(), false)
	if err != nil || hangups != 1 || result["ended"] != true || result["state"] != "idle" {
		t.Fatalf("hangup was not confirmed by the modem and Android: %v (%v), sends=%d", result, err, hangups)
	}
}

func TestDialNumber(t *testing.T) {
	for _, tc := range []struct{ input, region, want string }{
		{"(020) 7946-0123", "GB", "+442079460123"},
		{"02 1234 5678", "IT", "+390212345678"},
		{"010-5555-0123", "CN", "+861055550123"},
		{"+1 (202) 555-0123", "CN", "+12025550123"},
		{"10086", "", "10086"},
		{"12;kill", "CN", ""},
		{"*123#", "", ""},
		{"0123456789", "ZZ", ""},
		{"+0012345678", "CN", ""},
	} {
		got, err := dialNumber(object{"number": tc.input, "region": tc.region})
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("dialNumber(%q, %q) = %q, %v; want %q", tc.input, tc.region, got, err, tc.want)
		}
	}
}

func TestPhoneRegionsDefaultsToSIM(t *testing.T) {
	data := phoneRegions(t.Context(), func(_ context.Context, command string, args ...string) ([]byte, error) {
		if command != getpropPath || !slices.Equal(args, []string{"gsm.sim.operator.iso-country"}) {
			return nil, fmt.Errorf("unexpected region probe")
		}
		return []byte("cn,\n"), nil
	})
	regions := data["regions"].([]dialRegion)
	if data["preferred"] != "CN" || len(regions) < 200 ||
		!slices.Contains(regions, dialRegion{ISO: "CN", Code: 86}) ||
		!slices.Contains(regions, dialRegion{ISO: "GB", Code: 44}) {
		t.Fatal("SIM region or international calling codes unavailable")
	}
}

func TestZTESIMPhoneNumbersByICCID(t *testing.T) {
	const query = "icc_id:iso_country_code:phone_number_source_carrier:number:phone_number_source_ims"
	raw := strings.Join([]string{
		"Row: 0 icc_id=8900000000000000001, iso_country_code=gb, phone_number_source_carrier=NULL, number=020 7946 0123, phone_number_source_ims=",
		"Row: 1 icc_id=890000000000000000a, iso_country_code=cn, phone_number_source_carrier=, number=, phone_number_source_ims=+1 (202) 555-0123",
		"Row: 2 icc_id=8900000000000000003, iso_country_code=it, phone_number_source_carrier=02 1234 5678, number=02 1234 5679, phone_number_source_ims=",
		"Row: 3 icc_id=8900000000000000004, iso_country_code=, phone_number_source_carrier=, number=020 7946 0123, phone_number_source_ims=",
		"Row: 4 icc_id=8900000000000000005, iso_country_code=cn, phone_number_source_carrier=, number=10086, phone_number_source_ims=",
	}, "\n")
	got := zteSIMPhoneNumbers(t.Context(), func(_ context.Context, command string, args ...string) ([]byte, error) {
		if command != "/system/bin/content" ||
			!slices.Equal(args, []string{"query", "--uri", "content://telephony/siminfo", "--projection", query}) {
			t.Fatalf("unexpected SIM number query: %s %v", command, args)
		}
		return []byte(raw), nil
	})
	want := map[string]string{
		"8900000000000000001": "+44 2079460123",
		"890000000000000000A": "+1 2025550123",
		"8900000000000000003": "+39 0212345678",
	}
	if !maps.Equal(got, want) {
		t.Fatalf("SIM numbers = %v; want %v", got, want)
	}
}

func TestParsePhoneState(t *testing.T) {
	for _, tc := range []struct {
		generic, ring, foreground, background int
		want                                  string
	}{
		{0, 0, 0, -1, "idle"},
		{2, 0, 3, 0, "dialing"},
		{2, 0, 4, 0, "alerting"},
		{2, 0, 1, 2, "active"},
		{2, 0, 0, 2, "held"},
		{1, 5, 0, 0, "incoming"},
		{2, 0, -1, -1, "offhook"},
		{2, 0, 8, 0, "ending"},
	} {
		dump := fmt.Sprintf("last known state:\nPhone Id=0\nmCallState=%d\n"+
			"mPreciseCallState=Ringing call state: %d, Foreground call state: %d, Background call state: %d\n"+
			"local logs:\nmCallState=1\n", tc.generic, tc.ring, tc.foreground, tc.background)
		if got, ok := parsePhoneState(dump); !ok || got != tc.want {
			t.Errorf("parsePhoneState(%q) = %q, %v; want %q", dump, got, ok, tc.want)
		}
	}
}

func TestHangUpPhone(t *testing.T) {
	for _, entry := range []struct {
		result string
		ended  bool
		valid  bool
	}{
		{"Result: Parcel(00000000 00000001   '........')", true, true},
		{"Result: Parcel(00000000 00000000   '........')", false, true},
		{"Result: Parcel(fffffffa 00000000   '........')", false, false},
	} {
		run := func(_ context.Context, command string, args ...string) ([]byte, error) {
			want := []string{"call", "telecom", "31", "s16", "com.android.shell"}
			if command != "/system/bin/service" || !slices.Equal(args, want) {
				t.Fatalf("unexpected hang-up command: %s %v", command, args)
			}
			return []byte(entry.result), nil
		}
		result, err := hangUpPhone(t.Context(), run)
		if (err == nil) != entry.valid || entry.valid && result["ended"] != entry.ended {
			t.Fatalf("unexpected hanger result: %v, %v", result, err)
		}
	}
}

func TestCallHistoryPagination(t *testing.T) {
	var query string
	db := deviceCallLog{sqlite: "/sqlite", run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		query = args[len(args)-1]
		var rows strings.Builder
		for i := 31; i >= 1; i-- {
			fmt.Fprintf(&rows, "%d|1000|42|1|313233\n", i)
		}
		return []byte(rows.String()), nil
	}}
	page, err := db.history(t.Context(), object{"filter": "incoming", "cursor": "1000:45"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"type IN (1,3,5,6,7)", "date,0)=1000 AND _id<45", "ORDER BY COALESCE(date,0) DESC,_id DESC LIMIT 31", "CASE WHEN presentation=1"} {
		if !strings.Contains(query, want) {
			t.Errorf("missing %q from history query: %s", want, query)
		}
	}
	rows, ok := page["calls"].([]callHistoryEntry)
	if !ok || len(rows) != 30 || rows[0].Number != "123" || rows[0].Duration != 42 || page["next"] != "1000:2" {
		t.Fatalf("unexpected call history page: %+v", page)
	}
	if _, err := db.history(t.Context(), object{"cursor": "1000:invalid"}); err == nil {
		t.Fatal("invalid cursor was accepted")
	}
}

func TestObservedAnsweredHistoryMergesBeforeFilteringAndPaging(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 fixture builder is unavailable")
	}
	path := filepath.Join(t.TempDir(), "calls.db")
	sql := `CREATE TABLE calls(_id INTEGER PRIMARY KEY, date INTEGER, duration INTEGER, type INTEGER, number TEXT, presentation INTEGER);
INSERT INTO calls VALUES (1,100000,17,1,'+1 (202) 555-0101',1),(2,997000,0,3,'2025550133',1),(3,998000,0,3,'2025550144',1),
(4,999000,0,3,'2025550155',1),(5,999500,0,5,'2025550166',1);`
	if output, err := exec.Command(sqlite, path, sql).CombinedOutput(); err != nil {
		t.Fatalf("prepare SQLite fixture: %s %v", output, err)
	}
	db := deviceCallLog{path: path, observedIncoming: []callHistoryEntry{
		{ID: -100000, At: 100000, Type: 1, Number: "+12025550101", Duration: 16},
		{ID: -997000, At: 997000, Type: 1, Number: "+12025550133", Duration: -1},
		{ID: -999000, At: 999000, Type: 5, Number: "+12025550155"},
		{ID: -999500, At: 999500, Type: 5, Number: "+12025550166"},
	}}
	page, err := db.history(t.Context(), object{"filter": "incoming"})
	if err != nil {
		t.Fatal(err)
	}
	rows := page["calls"].([]callHistoryEntry)
	if len(rows) != 5 || rows[0].ID != 5 || rows[1].ID != -999000 || rows[1].Type != 5 || rows[2].ID != 3 ||
		rows[3].ID != -997000 || rows[3].Duration != -1 || rows[4].ID != 1 || rows[4].Duration != 17 {
		t.Fatalf("incorrect merge or duration: %+v", rows)
	}
	page, err = db.history(t.Context(), object{"filter": "missed"})
	if err != nil {
		t.Fatal(err)
	}
	if rows := page["calls"].([]callHistoryEntry); len(rows) != 1 || rows[0].ID != 3 {
		t.Fatalf("confirmed baseband answer appeared in missed list: %+v", rows)
	}
	page, err = db.history(t.Context(), object{"filter": "incoming", "cursor": "997000:-997000"})
	if err != nil {
		t.Fatal(err)
	}
	if rows := page["calls"].([]callHistoryEntry); len(rows) != 1 || rows[0].ID != 1 {
		t.Fatalf("invalid negative-ID pagination: %+v", rows)
	}
	if number, err := db.callbackNumber(t.Context(), object{"at": 997000, "id": -997000, "number": "wrong"}); number != "+12025550133" || err != nil {
		t.Fatalf("callback did not resolve the stored baseband number: %q %v", number, err)
	}
}

func TestCallBackUsesStoredNumber(t *testing.T) {
	var dialArgs []string
	db := deviceCallLog{sqlite: "sqlite3", run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "sqlite3" {
			query := args[len(args)-1]
			if !strings.Contains(query, "_id=65 AND COALESCE(date,0)=1000 AND presentation=1") {
				t.Errorf("callback did not match the selected public record: %s", query)
				return nil, nil
			}
			return fmt.Appendf(nil, "%x", "+86 123-0000"), nil
		}
		if name != "/system/bin/am" {
			t.Fatalf("unexpected command: %s", name)
		}
		dialArgs = args
		return []byte("Starting: Intent {...}\nStatus: ok\n"), nil
	}}
	input := object{"id": json.Number("65"), "at": json.Number("1000"), "number": "99999"}
	if err := db.callBack(t.Context(), input); err != nil {
		t.Fatal(err)
	}
	want := []string{"start", "-W", "--user", "0", "-n", "com.android.server.telecom/.components.UserCallActivity",
		"-a", "android.intent.action.CALL", "-d", "tel:+861230000"}
	if !slices.Equal(dialArgs, want) {
		t.Fatalf("callback was dispatched as %v", dialArgs)
	}
}

func TestCallBackRequiresCallableRecord(t *testing.T) {
	for _, row := range []string{"", "2d31", "2a31323323", "not hex"} {
		t.Run(fmt.Sprintf("%q", row), func(t *testing.T) {
			db := deviceCallLog{sqlite: "sqlite3", run: func(_ context.Context, name string, _ ...string) ([]byte, error) {
				if name != "sqlite3" {
					t.Fatalf("callback dispatched for invalid entry %q", row)
				}
				return []byte(row), nil
			}}
			if err := db.callBack(t.Context(), object{"id": json.Number("65"), "at": json.Number("1000")}); err == nil {
				t.Fatal("invalid entry was accepted")
			}
		})
	}
}

func TestZTEAcceptOnlyRingingCalls(t *testing.T) {
	for _, test := range []struct {
		state, reply   string
		send, accepted bool
	}{
		{"ACTIVE", "", false, false},
		{"DIALING", "", false, false},
		{"UNKNOWN", "", false, false},
		{"RINGING", "Result: Parcel(00000000    '....')", true, true},
		{"RINGING", "Result: Parcel(ffffffff    '....')", true, false},
	} {
		var sent bool
		ui := webUI{command: func(_ context.Context, cmd string, args ...string) ([]byte, error) {
			if cmd == "/system/bin/dumpsys" && args[len(args)-1] == "telecom" {
				return []byte("CallsManager:\n  mCalls:\n    [TC@1, " + test.state + "]\n  mCallAudioManager:\n"), nil
			}
			if cmd != "/system/bin/service" || !slices.Equal(args, []string{
				"call", "telecom", "36", "s16", "com.android.shell", "i32", "0",
			}) {
				t.Fatalf("unexpected auto-answer command: %s %q", cmd, args)
			}
			sent = true
			return []byte(test.reply), nil
		}}
		accepted, err := ui.acceptZTERingingCall(t.Context())
		if sent != test.send || accepted != test.accepted || (err != nil) != (test.send && !test.accepted) {
			t.Fatalf("%s: sent %v, accepted %v (%v)", test.state, sent, accepted, err)
		}
	}
}

func TestZTEBasebandAnswerRequiresOneConfirmedIncomingVoiceCall(t *testing.T) {
	const incoming = `+CLCC: 1,1,4,0,0,"+8613800001234",145`
	for _, test := range []struct {
		name       string
		calls      string
		reply      string
		switchSIM  bool
		wantSend   bool
		wantAnswer bool
	}{
		{"incoming voice", "AT+CLCC\r\n" + incoming + "\r\nOK", "OK", false, true, true},
		{"explicit modem rejection", incoming + "\nOK", "NO CARRIER", false, true, false},
		{"SIM changed", incoming + "\nOK", "OK", true, false, false},
		{"idle", "OK", "", false, false, false},
		{"waiting", "+CLCC: 1,1,5,0,0\nOK", "", false, false, false},
		{"data", "+CLCC: 1,1,4,1,0\nOK", "", false, false, false},
		{"outgoing", "+CLCC: 1,0,3,0,0\nOK", "", false, false, false},
		{"multiple calls", incoming + "\n+CLCC: 2,0,0,0,0\nOK", "", false, false, false},
		{"incomplete snapshot", incoming, "", false, false, false},
	} {
		for _, reject := range []bool{false, true} {
			command := "ATA"
			if reject {
				command = "AT+CHUP"
			}
			t.Run(test.name+"/"+command, func(t *testing.T) {
				parcel := func(answer string) []byte {
					encoded := []byte(answer)
					var out strings.Builder
					fmt.Fprintf(&out, "Result: Parcel(00000000 %08x", len(encoded))
					if len(encoded)%2 != 0 {
						encoded = append(encoded, 0)
					}
					for i := 0; i < len(encoded); i += 2 {
						fmt.Fprintf(&out, " %08x", uint32(encoded[i+1])<<16|uint32(encoded[i]))
					}
					out.WriteString(")")
					return []byte(out.String())
				}
				var sent bool
				zte := &zteAPI{}
				u := webUI{stock: stockAPI{zte: zte}, command: func(_ context.Context, cmd string, args ...string) ([]byte, error) {
					if cmd == "/system/bin/dumpsys" {
						return []byte("CallsManager:\n  mCalls:\n  mCallAudioManager:\n"), nil
					}
					if cmd != "/system/bin/service" || args[1] != zteATService {
						t.Fatalf("unexpected command: %s %v", cmd, args)
					}
					switch args[len(args)-1] {
					case "sendAt 0 AT+CLCC":
						if test.switchSIM {
							zte.slot.Store(1)
						}
						return parcel(test.calls), nil
					case "sendAt 0 " + command:
						sent = true
						return parcel(test.reply), nil
					default:
						t.Fatalf("unexpected modem command %q", args[len(args)-1])
						return nil, nil
					}
				}}
				call := u.acceptZTERingingCall
				if reject {
					call = u.rejectZTERingingCall
				}
				got, err := call(t.Context())
				if sent != test.wantSend || got != test.wantAnswer || (err != nil) != (test.wantSend && !test.wantAnswer) {
					t.Fatalf("sent %v, accepted %v, err %v", sent, got, err)
				}
			})
		}
	}
}

func TestTelecomStatusIncludesCallsBeforeRadioSetup(t *testing.T) {
	for _, test := range []struct {
		calls string
		state string
		known bool
	}{
		{"", "idle", true},
		{"    [TC@8, CONNECTING, callerInfo]\n", "dialing", true},
		{"  mPendingCall:TC@17\n", "dialing", true},
		{"    [TC@8, DIALING, callerInfo]\n", "dialing", true},
		{"    [TC@8, unknown OEM state]\n", "idle", false},
	} {
		dump := "Telecom state\nCallsManager:\n  mCalls:\n" + test.calls +
			"  mCallAudioManager:\n\nHistorically available calls:\n  mCalls: [TC@2, ACTIVE]\n"
		state, known := parseTelecomCalls(dump)
		if state != test.state || known != test.known {
			t.Errorf("current calls %q: got %s %v, want %s %v", test.calls, state, known, test.state, test.known)
		}
	}
}

func TestDialingTaskRetainsItsHangupWindow(t *testing.T) {
	const start = int64(1800000000000)
	task := callTask{At: start, State: "dialing", Number: "+12025550123"}
	task = updateCallTask(task, object{"state": "dialing"}, start+1000)
	for _, offset := range []int64{2000, 3200, 4600, 6300} {
		task = updateCallTask(task, object{"state": "idle", "idleConfirmed": true}, start+offset)
		if task.At == 0 || task.State != "dialing" {
			t.Fatal("a transient idle window cleared an outgoing call")
		}
	}
	task = updateCallTask(task, object{"state": "alerting"}, start+7000)
	task = updateCallTask(task, object{"state": "idle", "idleConfirmed": true}, start+8000)
	task = updateCallTask(task, object{"state": "idle", "idleConfirmed": true}, start+28000)
	if task.State != "alerting" {
		t.Fatal("a gap between readings was counted as continuous idle")
	}
	for _, offset := range []int64{30000, 32000, 34000, 36000, 38000, 40000} {
		task = updateCallTask(task, object{"state": "idle", "idleConfirmed": true}, start+offset)
	}
	if task.At != 0 {
		t.Fatal("continuous idle reports left an ended call in the task list")
	}
}

func TestHangupDispatchesToTelecomDuringAnIdleReport(t *testing.T) {
	sent := false
	ui := webUI{stock: stockAPI{zte: &zteAPI{}}, command: func(_ context.Context, command string, args ...string) ([]byte, error) {
		switch command {
		case "/system/bin/dumpsys":
			if args[len(args)-1] == "telecom" {
				return []byte("CallsManager:\n  mCalls:\n  mCallAudioManager:\n"), nil
			}
			return []byte("last known state:\nPhone Id=0\nmCallState=0\nlocal logs:\n"), nil
		case "/system/bin/service":
			if args[1] == "telecom" && args[2] == "34" && args[len(args)-1] == "com.android.shell" {
				sent = true
				return []byte("Result: Parcel(00000000 00000001   '........')"), nil
			}
			return []byte("Result: Parcel(00000000 00000002 004b004f '............')"), nil
		}
		return nil, fmt.Errorf("unexpected command: %s", command)
	}}
	result, err := ui.hangUpZTEPhone(t.Context(), true)
	if err != nil || !sent || result["ended"] != true {
		t.Fatalf("temporary idle skipped the explicit hangup: %v (%v), sent=%v", result, err, sent)
	}
}
