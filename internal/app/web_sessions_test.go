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
	call := func(cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899/v1/ui-diagnostics", strings.NewReader(`{"password":"`+sessionMarker+`"}`))
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		ui.ServeHTTP(w, r)
		return w
	}
	if got := call(&http.Cookie{Name: sessionCookieName, Value: token}); got.Code != 200 {
		t.Fatalf("a restored ZTE session could not access a local endpoint: %d", got.Code)
	}
	legacyPath := filepath.Join(t.TempDir(), "legacy.json")
	legacyStore := webSessions{path: legacyPath}
	legacy, err := legacyStore.create(password, "")
	if err != nil {
		t.Fatal(err)
	}
	ui.sessions = webSessions{path: legacyPath, seal: true}
	if got := call(&http.Cookie{Name: legacySessionCookieName, Value: legacy}); got.Code != 401 {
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
		result.Header().Get("X-M3A-Session") != "" {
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
		result.Header().Get("X-M3A-Session") != "expired" {
		t.Fatal("a revoked session survived restart")
	}
	if call(restarted, "ui-diagnostics", sessionMarker, second).Code != 200 {
		t.Fatal("logout revoked a separate browser session")
	}

	credential.Store("changed-fixture")
	restarted.authUntil = time.Time{}
	if result := call(restarted, "ui-diagnostics", sessionMarker, second); result.Code != 401 ||
		result.Header().Get("X-M3A-Session") != "expired" {
		t.Fatal("changing the administrator password did not revoke the old session")
	}
}
