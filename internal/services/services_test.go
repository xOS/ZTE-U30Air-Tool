package services

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"local/zte-u30air-tool/internal/statefile"
)

func TestTailscaleRefreshUsesLocalSocket(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "zte-tail-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	manager := Tailscale{dir: dir, binDir: t.TempDir()}
	listener, err := net.Listen("unix", manager.localSocket())
	if err != nil {
		t.Fatal(err)
	}
	queries := make(chan string, 2)
	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Host != "local-tailscaled.sock" || r.URL.Path != "/localapi/v0/status" {
			http.NotFound(w, r)
			return
		}
		peers := r.URL.Query().Get("peers")
		queries <- peers
		state := tailStatus{Backend: "Running", Version: "1.104.7", IPs: []string{"100.64.0.10"}, Self: &tailNode{DNSName: "router.example."}}
		if peers == "true" {
			state.Peer = map[string]tailNode{"key": {HostName: "second-node", Online: true}}
		}
		_ = json.NewEncoder(w).Encode(state)
	})}
	t.Cleanup(func() { _ = server.Close() })
	go server.Serve(listener)

	if _, err := manager.readStatus(t.Context(), manager.localSocket(), false); err != nil || <-queries != "false" {
		t.Fatalf("lightweight status did not use LocalAPI: %v", err)
	}
	state := manager.socketStatus(t.Context(), manager.localSocket(), "test")
	self, _ := state["self"].(*tailNode)
	peers, _ := state["peers"].([]tailNode)
	if state["backend"] != "Running" || self == nil || self.DNSName != "router.example." || len(self.IPs) != 1 ||
		len(peers) != 1 || peers[0].HostName != "second-node" || <-queries != "true" {
		t.Fatalf("full status did not populate the console view: %v", state)
	}
}

func TestTailscaleResetLoginKeepsRoutingSettings(t *testing.T) {
	manager := Tailscale{dir: t.TempDir()}
	if err := statefile.SaveJSON(manager.statePath(), map[string]string{"profile": "example"}); err != nil {
		t.Fatal(err)
	}
	if err := statefile.SaveJSON(manager.marker(), true); err != nil {
		t.Fatal(err)
	}
	if err := statefile.SaveJSON(filepath.Join(manager.dir, "config.json"), tailSettings{Hostname: "my-router", SOCKSPort: 1055}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Route(t.Context(), "reset-login", nil); err == nil {
		t.Fatal("reset was accepted without confirmation")
	}
	if state, err := manager.Route(t.Context(), "reset-login", map[string]any{"confirmed": true}); err != nil ||
		state["canResetLogin"] != false || state["autoStart"] != false {
		t.Fatalf("reset status = %v, %v", state, err)
	}
	if _, err := os.Stat(manager.statePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the previous login state was retained")
	}
	if manager.settings().Hostname != "my-router" {
		t.Fatal("reset discarded the saved device settings")
	}
}

func TestOpenListLogoutAndResetKeepNativeConfiguration(t *testing.T) {
	dir := t.TempDir()
	manager := NewOpenList(dir, dir)
	data := filepath.Join(dir, "data")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(data, "config.json")
	if err := statefile.SaveJSON(configPath, map[string]any{
		"jwt_secret": "previous-session-secret", "scheme": map[string]int{"http_port": 5248},
	}); err != nil {
		t.Fatal(err)
	}
	if err := statefile.SaveJSON(manager.initialPath(), openListInitialLogin{Username: "library", Password: "previous-password", Ready: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "openlist"), []byte(`#!/bin/sh
test "$1" = admin && test "$2" = set && test "$4" = --data || exit 1
printf 'admin user has been updated:\nusername: library\npassword: %s\n' "$3"
`), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Route(t.Context(), map[string]any{"action": "reset-login"}); err == nil {
		t.Fatal("reset was accepted without confirmation")
	}
	previousSecret := "previous-session-secret"
	for _, action := range []string{"logout", "reset-login"} {
		state, err := manager.Route(t.Context(), map[string]any{"action": action, "confirmed": true})
		if err != nil || state["processActive"] != false {
			t.Fatalf("%s should preserve stopped state: %v, %v", action, state, err)
		}
		var config struct {
			Secret string         `json:"jwt_secret"`
			Scheme map[string]int `json:"scheme"`
		}
		if err := statefile.ReadJSON(configPath, &config); err != nil || config.Secret == previousSecret || len(config.Secret) < 32 || config.Scheme["http_port"] != 5248 {
			t.Fatalf("%s did not rotate the session signing key while retaining configuration", action)
		}
		previousSecret = config.Secret
		login, err := manager.Route(t.Context(), map[string]any{"action": "credentials"})
		pwd, _ := login["initialPassword"].(string)
		if err != nil || login["username"] != "library" ||
			action == "logout" && pwd != "previous-password" || action == "reset-login" && len(pwd) < 32 {
			t.Fatalf("%s returned unexpected credentials", action)
		}
	}
}

func TestTailscaleSettings(t *testing.T) {
	manager := Tailscale{dir: t.TempDir()}
	_, err := manager.saveSettings(map[string]any{"hostname": "zte-r1", "loginServer": "https://headscale.example", "socksPort": 1080, "acceptRoutes": true,
		"exitNode": "100.64.0.4", "exitNodeAllowLAN": true, "advertiseRoutes": "192.168.43.19/24, fd00:42::/64 192.168.43.0/24"})
	if err != nil || manager.settings().SOCKSPort != 1080 || !manager.settings().AcceptRoutes {
		t.Fatalf("configuration did not persist: %v", err)
	}
	if _, err := manager.saveSettings(map[string]any{"hostname": "x", "loginServer": "https://a.example?bad=1", "socksPort": 8899}); err == nil {
		t.Fatal("accepted invalid configuration")
	}
	if manager.settings().Hostname != "zte-r1" {
		t.Fatal("invalid configuration replaced previous settings")
	}
	flags := strings.Join(manager.settings().routingFlags(), " ")
	for _, want := range []string{"--exit-node=100.64.0.4", "--exit-node-allow-lan-access=true", "--accept-routes=true", "--advertise-routes=192.168.43.0/24,fd00:42::/64"} {
		if !strings.Contains(flags, want) {
			t.Errorf("missing route flag %s", want)
		}
	}
}

func TestTailscaleAutoStartPreferenceIsIndependentOfDisconnect(t *testing.T) {
	manager := Tailscale{dir: t.TempDir()}
	ctx := context.Background()
	if manager.autoStart() {
		t.Fatal("autostart must default to off")
	}
	if _, err := manager.Route(ctx, "autostart", map[string]any{"enabled": true}); err == nil {
		t.Fatal("autostart enabled without a connected core")
	}
	if err := statefile.SaveJSON(manager.marker(), true); err != nil {
		t.Fatal(err)
	}
	if status, err := manager.Route(ctx, "disconnect", nil); err != nil || status["autoStart"] != true {
		t.Fatalf("disconnect changed the persisted preference: %v, %v", status, err)
	}
	if status, err := manager.Route(ctx, "autostart", map[string]any{"enabled": false}); err != nil ||
		status["autoStart"] != false || manager.autoStart() {
		t.Fatalf("autostart could not be turned off: %v, %v", status, err)
	}
}
func TestRelocateOpenListPaths(t *testing.T) {
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{
		"database":{"db_file":"/old/openlist/data/data.db","password":"/old/user-secret"},
		"scheme":{"http_port":5245,"key_file":"/old-other/private.key"},
		"log":{"name":"/old/openlist/data/log/log.log"},
		"temp_dir":"/old/openlist/data/temp"
	}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if !relocateOpenListPaths(cfg, "/old", "/new") || relocateOpenListPaths(cfg, "/old", "/new") {
		t.Fatal("relocation should apply only once")
	}
	for key, want := range map[string]string{
		"database": `{"db_file":"/new/openlist/data/data.db","password":"/old/user-secret"}`,
		"log":      `{"name":"/new/openlist/data/log/log.log"}`,
		"scheme":   `{"http_port":5245,"key_file":"/old-other/private.key"}`,
		"temp_dir": `"/new/openlist/data/temp"`,
	} {
		if string(cfg[key]) != want {
			t.Fatalf("%s = %s, want %s", key, cfg[key], want)
		}
	}
}
