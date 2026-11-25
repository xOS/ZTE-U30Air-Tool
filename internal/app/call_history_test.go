package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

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
