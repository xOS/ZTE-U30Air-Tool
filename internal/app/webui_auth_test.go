package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWebUILoginChecksFactoryStatus(t *testing.T) {
	stock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload object
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// The firmware fixture reports success on /set cmd 1 even for a wrong password.
		if r.URL.Path == "/set" && stockInt(payload, "cmd") == 1 {
			writeJSON(w, http.StatusOK, object{"code": 200})
			return
		}
		if r.URL.Path == "/info" && stockInt(payload, "cmd") == 215 {
			writeJSON(w, http.StatusOK, object{
				"code": 200, "conn_dev": []object{{"name": "Laptop"}}, "conn_dev_offline": []object{{"name": "Phone"}},
			})
			return
		}
		if r.URL.Path == "/info" && stockInt(payload, "cmd") == 181 {
			writeJSON(w, http.StatusOK, object{"LTE": object{"support": "1", "enable": "1"}})
			return
		}
		if r.URL.Path == "/info" && stockInt(payload, "cmd") == 176 ||
			r.URL.Path == "/query" && (stockInt(payload, "cmd") == 146 || stockInt(payload, "cmd") == 156) {
			writeJSON(w, http.StatusOK, object{"code": 200})
			return
		}
		if r.URL.Path != "/query" || stockInt(payload, "cmd") != 100 {
			t.Errorf("unexpected factory request to %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		code := 400
		if payload["logon_pwd"] == "correct" {
			code = 200
		}
		writeJSON(w, http.StatusOK, object{"code": code, "wifi_name": "Fixture", "simselect": 0, "logon_pwd": "hidden",
			"used_flow_today": "90", "used_flow_cur": "90", "used_flow": "320"})
	}))
	defer stock.Close()

	ui := &webUI{stock: stockAPI{base: stock.URL, client: stock.Client()}}
	post := func(path, password string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899"+path, strings.NewReader(`{"password":"`+password+`"}`))
		result := httptest.NewRecorder()
		ui.ServeHTTP(result, req)
		return result
	}
	for _, step := range []struct {
		path, password string
		want           int
	}{
		{"/v1/login", "wrong", http.StatusUnauthorized},
		{"/v1/dashboard", "wrong", http.StatusUnauthorized},
		{"/v1/login", "correct", http.StatusOK},
		{"/v1/dashboard", "correct", http.StatusOK},
		{"/v1/wifi", "correct", http.StatusOK},
		{"/v1/devices", "correct", http.StatusOK},
	} {
		result := post(step.path, step.password)
		if result.Code != step.want || strings.Contains(result.Body.String(), "hidden") {
			t.Errorf("%s returned HTTP %d, want %d", step.path, result.Code, step.want)
		}
		if step.path == "/v1/devices" && step.want == http.StatusOK {
			var body object
			if err := json.Unmarshal(result.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			for key, name := range map[string]string{"sta_online": "Laptop", "sta_offline": "Phone"} {
				list := asList(body[key])
				if len(list) != 1 || asObject(list[0])["name"] != name {
					t.Errorf("incorrect %s: %v", key, list)
				}
			}
		}
	}
	ui.authUntil = time.Time{}
	if result := post("/v1/dashboard", "correct"); result.Code != http.StatusOK {
		t.Fatalf("saved credentials did not work after authorization cache expired: %s", result.Body.String())
	}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899/v1/advanced/read",
		strings.NewReader(`{"password":"correct","group":"移动网络"}`))
	result := httptest.NewRecorder()
	ui.ServeHTTP(result, req)
	var advanced object
	if err := json.Unmarshal(result.Body.Bytes(), &advanced); err != nil {
		t.Fatal(err)
	}
	if result.Code != http.StatusOK || nested(advanced, "mobile.base.simselect") != float64(0) ||
		nested(advanced, "bands.detail.LTE.enable") != "1" || strings.Contains(result.Body.String(), "hidden") ||
		nested(advanced, "traffic.base.used_flow_cur") != "320" || nested(advanced, "traffic.base.used_flow_today") != "90" {
		t.Errorf("advanced response did not contain the expected card data")
	}
}
