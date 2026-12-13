package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestSMSParametersUseModemValuesAndVerifyWrites(t *testing.T) {
	var center = "2B3132333435"
	parameters := "17,244,0,0"
	send := func(_ context.Context, at string) (string, error) {
		switch {
		case at == "AT+CSCA?":
			return fmt.Sprintf("+CSCA: %q,145\r\nOK", center), nil
		case at == "AT+CSMP?":
			return "+CSMP: " + parameters + "\r\nOK", nil
		case strings.HasPrefix(at, "AT+CSMP="):
			parameters = strings.TrimPrefix(at, "AT+CSMP=")
			return "OK", nil
		case at == `AT+CSCA="+123456",145`:
			center = "+123456"
			return "OK", nil
		default:
			t.Fatalf("unexpected modem command: %s", at)
			return "", nil
		}
	}
	view, err := readOrSaveExternalSMSParameters(t.Context(), send, nil)
	if err != nil || view["center"] != "+12345" || view["report"] != "0" || view["validity"] != "244" {
		t.Fatalf("actual SMS parameters: %v, %v", view, err)
	}
	view, err = readOrSaveExternalSMSParameters(t.Context(), send, object{"action": "save", "report": "1", "center": "+123456"})
	if err != nil || view["center"] != "+123456" || view["validity"] != "244" || view["report"] != "1" || parameters != "49,244,0,0" {
		t.Fatalf("saved SMS parameters: %v, %v, %s", view, err, parameters)
	}
}

func TestExternalUSSDWithAsynchronousCarrierResponse(t *testing.T) {
	view, err := externalUSSDResult("OK\r\n+CUSD: 1, \"4F60597D\", 72\r\n")
	if err != nil || view["text"] != "你好" || view["reply"] != true {
		t.Fatalf("unexpected USSD menu: %v, %v", view, err)
	}
	view, err = externalUSSDResult("OK\r\n+CUSD: 2\r\n")
	if err != nil || view["text"] == "" || view["reply"] != false {
		t.Fatalf("unexpected closed session: %v, %v", view, err)
	}
	if _, err := externalUSSDResult("OK\r\n+CUSD: 4\r\n"); err == nil {
		t.Fatal("unsupported USSD operation returned success")
	}
}
