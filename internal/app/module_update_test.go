package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type updateTestTransport func(*http.Request) (*http.Response, error)

func (f updateTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestModuleOnlineUpdateFallsBackAndStagesVerifiedArchive(t *testing.T) {
	temp := t.TempDir()
	props := []byte("id=ZTE-U30Air-Tool\nversion=2.12.0\nversionCode=461\n")
	var archive bytes.Buffer
	zipper := zip.NewWriter(&archive)
	for _, name := range []string{
		"module.prop", "customize.sh", "device.sh", "service.sh", "post-fs-data.sh", "uninstall.sh",
		"web/index.html", "web/pkg/zte_ui_bg.wasm", "bin/zte-u30air-tool", "bin/zte-ims-sms",
		"bin/openlist", "bin/tailscale", "bin/tailscaled", "bin/lpac",
		"META-INF/com/google/android/update-binary", "META-INF/com/google/android/updater-script",
	} {
		entry, err := zipper.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		content := []byte("fixture")
		if name == "module.prop" {
			content = props
		}
		if _, err := entry.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zipper.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archive.Bytes())
	target := moduleVersion{Version: "2.12.0", VersionCode: 461}
	foreign := moduleRelease{moduleVersion: target, URL: moduleAsset("github", target.Version),
		SHA256: hex.EncodeToString(sum[:]), Size: int64(archive.Len())}
	index, err := json.Marshal(foreign)
	if err != nil {
		t.Fatal(err)
	}
	var requests []string
	tampered := true
	client := &http.Client{Transport: updateTestTransport(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req.URL.String())
		status, body := http.StatusOK, index
		switch req.URL.String() {
		case moduleFeed("domestic"):
			status, body = http.StatusServiceUnavailable, nil
		case moduleFeed("github"):
		case foreign.URL:
			body = archive.Bytes()
			if tampered {
				body = bytes.Clone(body)
				body[len(body)-1] ^= 1
			}
		default:
			t.Fatalf("unexpected download: %s", req.URL)
		}
		return &http.Response{StatusCode: status, ContentLength: int64(len(body)),
			Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	rel, err := (&moduleUpdater{}).findModuleRelease(t.Context(), client, "auto", 460)
	if err != nil || rel.moduleVersion != target || rel.Source != "github" ||
		!slices.Equal(requests, []string{moduleFeed("domestic"), moduleFeed("github")}) {
		t.Fatalf("incorrect fallback: %+v, %v, %v", rel, err, requests)
	}
	u := &moduleUpdater{installed: moduleVersion{Version: "2.11.0", VersionCode: 460},
		staged: filepath.Join(temp, "staged"), state: filepath.Join(temp, "module-update.json")}
	installs := 0
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		installs++
		if name != "magisk" || len(args) != 2 || args[0] != "--install-module" {
			t.Fatalf("unexpected install: %s %v", name, args)
		}
		if err := verifyModuleZIP(args[1], target); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(u.staged, 0700); err != nil {
			t.Fatal(err)
		}
		return nil, os.WriteFile(filepath.Join(u.staged, "module.prop"), props, 0600)
	}
	if err := u.install(t.Context(), client, rel, "github", run); err == nil || !strings.Contains(err.Error(), "SHA-256") || installs != 0 {
		t.Fatalf("checksum failure must prevent Magisk install: installs=%d, %v", installs, err)
	}
	tampered = false
	if err := u.install(t.Context(), client, rel, "github", run); err != nil || installs != 1 || u.pending() != target {
		t.Fatalf("verified archive should stage once: installs=%d, %v", installs, err)
	}
	u.latest = rel
	if _, err := u.route(object{"action": "install", "source": "github", "versionCode": 461}, run); err == nil {
		t.Fatal("accepted a second install with a version already staged")
	}
	// Background staging must use exactly the same Magisk command, never reboot.
	scheduled := &moduleUpdater{installed: u.installed, staged: filepath.Join(temp, "automatic"), state: filepath.Join(temp, "auto.json")}
	if _, err := scheduled.route(object{"action": "automatic", "enabled": true, "source": "github"}, run); err != nil {
		t.Fatal(err)
	}
	u = scheduled
	scheduled.automaticUpdate(t.Context(), time.Now(), run, func(time.Duration) *http.Client { return client })
	if installs != 2 || scheduled.pending() != target || scheduled.phase != "done" {
		t.Fatalf("automatic module staging failed: %s", scheduled.failure)
	}
	scheduled.automaticUpdate(t.Context(), time.Now().Add(25*time.Hour), run, func(time.Duration) *http.Client { t.Fatal("pending release was ignored"); return nil })
	downloads, _ := filepath.Glob(filepath.Join(temp, "module-update-*.zip"))
	if len(downloads) != 0 {
		t.Fatalf("temporary downloads were left behind: %v", downloads)
	}
}

func TestAPKUpdateUsesOnlyMatchingApplication(t *testing.T) {
	var apk bytes.Buffer
	writer := zip.NewWriter(&apk)
	for _, name := range []string{"AndroidManifest.xml", "classes.dex", "assets/start.sh", "assets/zte.zip", "assets/module.prop"} {
		f, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write([]byte("id=ZTE-U30Air-Tool\nversion=3.1.0\nversionCode=488\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	name := filepath.Join(dir, "ZTE.apk")
	if err := os.WriteFile(name, apk.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if verifyAPK(name, moduleVersion{"3.0.0", 487}) == nil {
		t.Fatal("accepted incorrect APK version")
	}
	sum := sha256.Sum256(apk.Bytes())
	url := moduleReleaseURL + "/download/v3.1.0/ZTE-U30Air-Tool-v3.1.0.apk"
	feed := object{"version": "3.1.0", "versionCode": 488, "zipUrl": moduleAsset("github", "3.1.0"), "sha256": strings.Repeat("0", 64), "size": 100}
	client := &http.Client{Transport: updateTestTransport(func(req *http.Request) (*http.Response, error) {
		body, err := json.Marshal(feed)
		if err != nil {
			t.Fatal(err)
		}
		switch req.URL.String() {
		case moduleFeed("github"):
		case url:
			body = apk.Bytes()
		default:
			t.Fatalf("unexpected request %s", req.URL)
		}
		return &http.Response{StatusCode: 200, ContentLength: int64(len(body)), Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	u := &moduleUpdater{apk: true, installed: moduleVersion{"3.0.0", 487}, state: filepath.Join(dir, "apk-update.json")}
	if _, err := u.fetchModuleRelease(t.Context(), client, "github"); err == nil {
		t.Fatal("APK fell back to module ZIP")
	}
	feed["apkUrl"], feed["apkSize"], feed["apkSha256"] = url, apk.Len(), hex.EncodeToString(sum[:])
	rel, err := u.fetchModuleRelease(t.Context(), client, "github")
	if err != nil || rel.URL != url {
		t.Fatalf("bad APK release %+v: %v", rel, err)
	}
	module, err := (&moduleUpdater{}).fetchModuleRelease(t.Context(), client, "github")
	if err != nil || module.URL != feed["zipUrl"] {
		t.Fatal("module no longer uses ZIP")
	}
	count := 0
	install := func(_ context.Context, cmd string, args ...string) ([]byte, error) {
		count++
		if cmd != "/system/bin/sh" || len(args) != 5 || !strings.Contains(args[1], "pm install -r --pkg com.aapls.zte.u30air") {
			t.Fatalf("wrong installer %s %v", cmd, args)
		}
		if err := verifyAPK(args[4], rel.moduleVersion); err != nil {
			t.Fatal(err)
		}
		return []byte("Success\n"), nil
	}
	bad := rel
	bad.SHA256 = strings.Repeat("0", 64)
	if u.install(t.Context(), client, bad, "github", install) == nil || count != 0 {
		t.Fatal("installed corrupt APK")
	}
	if err := u.install(t.Context(), client, rel, "github", install); err != nil || count != 1 {
		t.Fatalf("APK install failed: %v", err)
	}
	// Start a new service instance with a legacy source-only preference.
	u = &moduleUpdater{apk: true, installed: u.installed, state: u.state}
	if err := os.WriteFile(u.state, []byte(`{"source":"auto"}`), 0600); err != nil {
		t.Fatal(err)
	}
	disabled := func(time.Duration) *http.Client { t.Fatal("unexpected update check"); return nil }
	now := time.Now()
	u.automaticUpdate(t.Context(), now, install, disabled)
	if _, err := u.route(object{"action": "automatic", "enabled": true, "source": "github"}, install); err != nil {
		t.Fatal(err)
	}
	// Simulate a service restart and a busy network before the first check.
	restarted := &moduleUpdater{apk: true, state: u.state, installed: u.installed, blocker: func() string { return "busy" }}
	restarted.automaticUpdate(t.Context(), now, install, disabled)
	restarted.blocker = nil
	restarted.automaticUpdate(t.Context(), now, install, func(time.Duration) *http.Client { return client })
	if restarted.phase != "restarting" || count != 2 || restarted.pending().VersionCode != 0 {
		t.Fatalf("APK was not applied without a device restart: %+v", restarted)
	}
	if _, err := restarted.route(object{"action": "check", "source": "github"}, install); err == nil {
		t.Fatal("accepted concurrent update")
	}
	next := &moduleUpdater{apk: true, state: u.state, installed: rel.moduleVersion}
	next.automaticUpdate(t.Context(), now.Add(time.Hour), install, disabled)
	next.automaticUpdate(t.Context(), now.Add(25*time.Hour), install, func(time.Duration) *http.Client { return client })
	if count != 2 || next.phase != "done" {
		t.Fatal("reinstalled current version")
	}
	if _, err := next.route(object{"action": "automatic", "enabled": false, "source": "github"}, install); err != nil {
		t.Fatal(err)
	}
	next.automaticUpdate(t.Context(), now.Add(50*time.Hour), install, disabled)
}
