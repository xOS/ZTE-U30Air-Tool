package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestZTEBrowserSessionRestoresWithoutFactoryLogin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store := webSessions{path: path, seal: true}
	const password = "sealed-fixture"
	token, err := store.create(password, "")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), password) || strings.Contains(string(raw), token) {
		t.Fatal("the ZTE session store exposed a credential")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a local ZTE session attempted to log in to the factory server")
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()
	ui := &webUI{stock: stockAPI{zte: &zteAPI{client: server.Client(), base: server.URL}}, sessions: webSessions{path: path, seal: true}}
	call := func(marker string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899/v1/ui-diagnostics", strings.NewReader(`{"password":"`+marker+`"}`))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		ui.ServeHTTP(w, r)
		return w
	}
	if got := call(sessionMarker, &http.Cookie{Name: sessionCookieName, Value: token}); got.Code != 200 {
		t.Fatalf("a restored ZTE session could not access a local endpoint: %d", got.Code)
	}
	if got := call(legacySessionMarker, &http.Cookie{Name: legacySessionCookieName, Value: token}); got.Code != 200 {
		t.Fatalf("a previously issued session could not access a local endpoint: %d", got.Code)
	}
	if got := call(legacySessionMarker, nil); got.Code != 401 {
		t.Fatalf("an old browser marker without a session was accepted: %d", got.Code)
	}
	legacyPath := filepath.Join(t.TempDir(), "legacy.json")
	legacyStore := webSessions{path: legacyPath}
	legacy, err := legacyStore.create(password, "")
	if err != nil {
		t.Fatal(err)
	}
	ui.sessions = webSessions{path: legacyPath, seal: true}
	if got := call(sessionMarker, &http.Cookie{Name: legacySessionCookieName, Value: legacy}); got.Code != 401 {
		t.Fatalf("a cold legacy session did not request a fresh login: %d", got.Code)
	}
}

func TestWebSessionSurvivesRestartAndFactoryOutageUntilLogout(t *testing.T) {
	var unavailable atomic.Bool
	var credential atomic.Value
	credential.Store("initial-fixture")
	stock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload object
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		password := credential.Load().(string)
		switch {
		case unavailable.Load():
			writeJSON(w, http.StatusOK, object{"code": 400})
		case stockInt(payload, "logon_pwd_ignore") == 1 || payload["logon_pwd"] == password:
			writeJSON(w, http.StatusOK, object{"code": 200, "normal_logon_pwd": password})
		default:
			writeJSON(w, http.StatusOK, object{"code": 400})
		}
	}))
	defer stock.Close()
	path := filepath.Join(t.TempDir(), "sessions.json")
	newUI := func() *webUI {
		return &webUI{stock: stockAPI{base: stock.URL, client: stock.Client()}, sessions: webSessions{path: path}}
	}
	call := func(ui *webUI, route, password string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899/v1/"+route,
			strings.NewReader(`{"password":"`+password+`"}`))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		ui.ServeHTTP(w, r)
		return w
	}
	ui := newUI()
	if response := call(ui, "login", "wrong", nil); response.Code != 401 || len(response.Result().Cookies()) != 0 {
		t.Fatal("incorrect password created a login session")
	}
	login := call(ui, "login", "initial-fixture", nil)
	if login.Code != 200 {
		t.Fatalf("login returned %d", login.Code)
	}
	cookie := login.Result().Cookies()[0]
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge <= 0 {
		t.Fatal("login did not set a persistent HttpOnly cookie")
	}
	saved, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(saved), "initial-fixture") || strings.Contains(string(saved), cookie.Value) {
		t.Fatal("session store contains an unprotected password or cookie")
	}
	if call(ui, "ui-diagnostics", sessionMarker, nil).Code != 401 {
		t.Fatal("the browser marker alone granted access")
	}

	unavailable.Store(true)
	ui.authUntil = time.Time{}
	if result := call(ui, "ui-diagnostics", sessionMarker, cookie); result.Code != 200 {
		t.Fatalf("factory outage knocked out an established session: %d", result.Code)
	}
	restarted := newUI()
	if result := call(restarted, "ui-diagnostics", sessionMarker, cookie); result.Code != 503 ||
		result.Header().Get("X-ZTE-Session") != "" {
		t.Fatalf("a cold factory outage was treated as logout: %d", result.Code)
	}
	unavailable.Store(false)
	restarted.sessionRetryAt = time.Time{}
	if call(restarted, "ui-diagnostics", sessionMarker, cookie).Code != 200 {
		t.Fatal("session could not be restored after restart")
	}
	secondLogin := call(restarted, "login", "initial-fixture", nil)
	if secondLogin.Code != 200 {
		t.Fatalf("second login returned %d", secondLogin.Code)
	}
	second := secondLogin.Result().Cookies()[0]
	if result := call(restarted, "logout", sessionMarker, cookie); result.Code != 200 ||
		result.Result().Cookies()[0].MaxAge >= 0 {
		t.Fatal("logout did not revoke and clear the cookie")
	}
	restarted = newUI()
	if result := call(restarted, "ui-diagnostics", sessionMarker, cookie); result.Code != 401 ||
		result.Header().Get("X-ZTE-Session") != "expired" {
		t.Fatal("a revoked session survived restart")
	}
	if call(restarted, "ui-diagnostics", sessionMarker, second).Code != 200 {
		t.Fatal("logout revoked a separate browser session")
	}

	credential.Store("changed-fixture")
	restarted.authUntil = time.Time{}
	if result := call(restarted, "ui-diagnostics", sessionMarker, second); result.Code != 401 ||
		result.Header().Get("X-ZTE-Session") != "expired" {
		t.Fatal("changing the administrator password did not revoke the old session")
	}
}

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
