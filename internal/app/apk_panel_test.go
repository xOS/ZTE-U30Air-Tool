package app

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

func TestAPKPanelControlWithoutWeb(t *testing.T) {
	dir, err := os.MkdirTemp("", "zte-panel-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ui := &webUI{assets: dir, moduleUpdate: &moduleUpdater{apk: true, installed: moduleVersion{"3.1.0", 488}}}
	p := &apkPanel{dir: dir, ui: ui, bind: "127.0.0.1"}
	ui.panel = p
	if err := statefile.SaveJSON(p.configPath(), panelConfig{Port: 8899}); err != nil {
		t.Fatal(err)
	}
	if err := p.init(); err != nil {
		t.Fatal(err)
	}
	defer p.close()
	go p.serve()
	command := func(request panelRequest) object {
		t.Helper()
		c, err := net.DialTimeout("unix", filepath.Join(dir, controlSocket), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(3 * time.Second))
		if err := json.NewEncoder(c).Encode(request); err != nil {
			t.Fatal(err)
		}
		var reply object
		if err := json.NewDecoder(c).Decode(&reply); err != nil {
			t.Fatal(err)
		}
		if stockInt(reply, "pid") != os.Getpid() || stockInt(reply, "versionCode") != 488 {
			t.Fatalf("core not ready: %v", reply)
		}
		return reply
	}
	if resp := command(panelRequest{Action: "status"}); resp["running"] != false {
		t.Fatal(resp)
	}
	reserve := func() net.Listener {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	free := reserve()
	port := free.Addr().(*net.TCPAddr).Port
	address := free.Addr().String()
	free.Close()
	if resp := command(panelRequest{Action: "port", Port: port}); resp["running"] != false || stockInt(resp, "port") != port {
		t.Fatal(resp)
	}
	if resp := command(panelRequest{Action: "enable", Enabled: true}); resp["running"] != true {
		t.Fatal(resp)
	}
	occupied := reserve()
	defer occupied.Close()
	for _, bad := range []int{0, 80, 8080, 65536, occupied.Addr().(*net.TCPAddr).Port} {
		if resp := command(panelRequest{Action: "port", Port: bad}); resp["error"] == nil || stockInt(resp, "port") != port {
			t.Fatal(resp)
		}
	}
	check := func(addr string, open bool) {
		t.Helper()
		conn, err := net.DialTimeout("tcp4", addr, time.Second)
		if conn != nil {
			conn.Close()
		}
		if (err == nil) != open {
			t.Fatalf("listener %s open=%v, err=%v", addr, open, err)
		}
	}
	check(address, true)
	next := reserve()
	other := next.Addr().(*net.TCPAddr).Port
	next.Close()
	if resp := command(panelRequest{Action: "port", Port: other}); resp["error"] != nil {
		t.Fatal(resp)
	}
	check(address, false)
	address = "127.0.0.1:" + strconv.Itoa(other)
	check(address, true)
	if resp := command(panelRequest{Action: "enable", Enabled: false}); resp["running"] != false {
		t.Fatal(resp)
	}
	check(address, false)
	if resp := command(panelRequest{Action: "status"}); resp["running"] != false {
		t.Fatal(resp)
	}
	var saved panelConfig
	if statefile.ReadJSON(p.configPath(), &saved) != nil || saved.Enabled || saved.Port != other {
		t.Fatalf("panel settings not saved: %+v", saved)
	}
}

func TestAPKIndependentLogin(t *testing.T) {
	const factory = "zte-factory-fixture"
	const panel = "zte-panel-fixture"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body object
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["changelogon_pwd"] != nil {
			t.Error("attempted to modify the factory password")
		}
		if body["logon_pwd"] != factory {
			writeJSON(w, 200, object{"code": 400})
			return
		}
		writeJSON(w, 200, object{"code": 200})
	}))
	defer backend.Close()
	dir := t.TempDir()
	ui := &webUI{stock: stockAPI{base: backend.URL, client: backend.Client()}, sessions: webSessions{path: filepath.Join(dir, "sessions.json"), seal: true}, moduleUpdate: &moduleUpdater{apk: true}}
	p := &apkPanel{dir: dir, ui: ui, config: panelConfig{Port: 8899}}
	ui.panel = p
	call := func(route string, input object, cookie *http.Cookie) *httptest.ResponseRecorder {
		body, _ := json.Marshal(input)
		r := httptest.NewRequest("POST", "http://127.0.0.1:8899/v1/"+route, bytes.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		ui.ServeHTTP(w, r)
		return w
	}
	login := func(password string) *http.Cookie {
		t.Helper()
		res := call("login", object{"password": password}, nil)
		if res.Code != 200 || len(res.Result().Cookies()) != 1 {
			t.Fatalf("login failure: %v", res.Body)
		}
		return res.Result().Cookies()[0]
	}
	old := login(factory)
	if got := p.command(panelRequest{Action: "password", Factory: "wrong", Password: panel}); got["error"] == nil {
		t.Fatal("accepted wrong factory password")
	}
	if got := p.command(panelRequest{Action: "password", Factory: factory, Password: panel}); got["error"] != nil {
		t.Fatal(got)
	}
	raw, err := os.ReadFile(p.configPath())
	if err != nil || bytes.Contains(raw, []byte(factory)) || bytes.Contains(raw, []byte(panel)) {
		t.Fatal("credential persisted in plaintext")
	}
	if err = json.Unmarshal(raw, &p.config); err != nil {
		t.Fatal(err)
	}
	if got := call("ui-diagnostics", object{"password": sessionMarker}, old); got.Code != 401 {
		t.Fatal("old session still valid")
	}
	for _, route := range []string{"login", "ui-diagnostics"} {
		if got := call(route, object{"password": factory}, nil); got.Code != 401 {
			t.Fatal("accepted factory credential directly")
		}
	}
	current := login(panel)
	if got := call("ui-diagnostics", object{"password": sessionMarker}, current); got.Code != 200 {
		t.Fatal(got.Body)
	}
	if got := call("stock/set", object{"cmd": 123, "changelogon_pwd": "zte-replacement"}, current); got.Code == 200 {
		t.Fatal("accepted the stock change form without verification")
	}
	const route = "device/panel-password"
	const replaced = "zte-replacement"
	if got := call(route, object{"action": "status"}, current); got.Code != 200 ||
		!bytes.Contains(got.Body.Bytes(), []byte(`"customPassword":true`)) {
		t.Fatal("native setting not reflected on web")
	}
	save := func(old, value, confirm string, cookie *http.Cookie) *httptest.ResponseRecorder {
		return call(route, object{"password": sessionMarker, "action": "save", "factory": old, "newPassword": value, "confirm": confirm}, cookie)
	}
	if got := save(factory, replaced, replaced, nil); got.Code != 401 {
		t.Fatal("changed password without a session")
	}
	for _, args := range [][3]string{
		{"wrong", replaced, replaced}, {factory, replaced, ""}, {factory, replaced, panel},
		{factory, factory, factory}, {factory, "short", "short"},
	} {
		if got := save(args[0], args[1], args[2], current); got.Code == 200 {
			t.Fatal("accepted invalid credentials")
		}
	}
	if got := save(factory, replaced, replaced, current); got.Code != 200 || len(got.Result().Cookies()) != 1 || got.Result().Cookies()[0].MaxAge >= 0 {
		t.Fatal("web change did not clear browser cookie", got.Body)
	}
	if got := call(route, object{"action": "status", "password": sessionMarker}, current); got.Code != 401 {
		t.Fatal("web change did not revoke old session")
	}
	if p.command(panelRequest{Action: "status"})["customPassword"] != true {
		t.Fatal("web change not visible to APK")
	}
	if got := call("login", object{"password": panel}, nil); got.Code != 401 {
		t.Fatal("old panel password still valid")
	}
	login("zte-replacement")
}

func TestInstallFormatMatchesFooterAndUpdater(t *testing.T) {
	for _, tc := range []struct {
		apk  bool
		want string
	}{{true, "APK"}, {false, "Magisk 模块"}} {
		dir := t.TempDir()
		updater := &moduleUpdater{apk: tc.apk, state: filepath.Join(dir, "update.json"), staged: filepath.Join(dir, "pending"), installed: moduleVersion{"3.2.1", 491}}
		ui := &webUI{release: updater.installed.Version, moduleUpdate: updater}
		page := httptest.NewRecorder()
		ui.static(page, httptest.NewRequest(http.MethodGet, "/bark-labels.js", nil))
		status, err := updater.route(object{"action": "status"}, nil)
		if err != nil || status["installFormat"] != tc.want || status["apk"] != tc.apk ||
			!bytes.Contains(page.Body.Bytes(), []byte("const zteInstallFormat = "+strconv.Quote(tc.want)+";")) {
			t.Fatalf("inconsistent install format %q: %v, %v", tc.want, status, err)
		}
	}
}
