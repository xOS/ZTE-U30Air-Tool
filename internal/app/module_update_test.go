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
	rel, err := findModuleRelease(t.Context(), client, "auto", 460)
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
	downloads, _ := filepath.Glob(filepath.Join(temp, "module-update-*.zip"))
	if len(downloads) != 0 {
		t.Fatalf("temporary downloads were left behind: %v", downloads)
	}
}
