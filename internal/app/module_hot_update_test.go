package app

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func hotUpdateFixture(t *testing.T) (string, string, moduleHotStatus) {
	t.Helper()
	active, staged := t.TempDir(), t.TempDir()
	from, target := moduleVersion{Version: "2.12.0", VersionCode: 464}, moduleVersion{Version: "2.12.1", VersionCode: 465}
	for folder, version := range map[string]moduleVersion{active: from, staged: target} {
		files := map[string]string{
			"module.prop":             fmt.Sprintf("id=ZTE-U30Air-Tool\nversion=%s\nversionCode=%d\n", version.Version, version.VersionCode),
			"service.sh":              "startup",
			"system/etc/dnsmasq.conf": "hotspot",
			"bin/tailscale":           "network core",
			consoleBinary:             version.Version,
			"web/index.html":          version.Version,
		}
		for name, content := range files {
			full := filepath.Join(folder, name)
			if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
				t.Fatal(err)
			}
			mode := fs.FileMode(0644)
			if name == consoleBinary {
				mode = 0755
			}
			if err := os.WriteFile(full, []byte(content), mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	digest, err := classifyModuleHot(active, staged)
	if err != nil || digest == "" {
		t.Fatalf("console-only package should qualify: %q %v", digest, err)
	}
	return active, staged, moduleHotStatus{From: from, Target: target, Digest: digest}
}

func TestZTEHotStagingDigest(t *testing.T) {
	active, staged := os.Getenv("ZTE_HOT_ACTIVE"), os.Getenv("ZTE_HOT_STAGED")
	if active == "" || staged == "" {
		t.Skip("set ZTE_HOT_ACTIVE and ZTE_HOT_STAGED to classify a device staging tree")
	}
	digest, err := classifyModuleHot(active, staged)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	t.Logf("digest=%s", digest)
}

func TestModuleHotUpdateRejectsChangesOutsideConsole(t *testing.T) {
	for _, name := range []string{"service.sh", "system/etc/dnsmasq.conf", "bin/tailscale", "new-boot.sh"} {
		t.Run(name, func(t *testing.T) {
			active, staged, _ := hotUpdateFixture(t)
			if err := os.WriteFile(filepath.Join(staged, name), []byte("changed"), 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := classifyModuleHot(active, staged); err == nil {
				t.Fatal("changed boot or system component was eligible for hot update")
			}
		})
	}
}

func TestModuleHotUpdateSwapAndRollback(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			active, staged, status := hotUpdateFixture(t)
			stops, starts := 0, 0
			run := moduleHotRuntime{
				check: func() error { return nil },
				label: func(string) error { return nil },
				stop: func(int, fs.FileInfo) error {
					stops++
					return nil
				},
				start: func() (*os.Process, error) {
					starts++
					return &os.Process{Pid: 80 + starts}, nil
				},
				healthy: func(_ *os.Process, version moduleVersion) error {
					if fail && version == status.Target {
						return errors.New("new console failed")
					}
					return nil
				},
			}
			err := applyStagedConsole(active, staged, 79, status, run)
			want, calls := status.Target, 1
			if fail {
				want, calls = status.From, 2
				if err == nil || !strings.Contains(err.Error(), "已恢复旧版") {
					t.Fatalf("expected confirmed rollback, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if stops != calls || starts != calls {
				t.Fatalf("unexpected stop and restart counts: %d/%d", stops, starts)
			}
			for _, name := range []string{consoleBinary, "web/index.html"} {
				data, err := os.ReadFile(filepath.Join(active, name))
				if err != nil || string(data) != want.Version {
					t.Fatalf("%s after update: %q, %v", name, data, err)
				}
				data, err = os.ReadFile(filepath.Join(staged, name))
				if err != nil || string(data) != status.Target.Version {
					t.Fatalf("Magisk staging changed: %q, %v", data, err)
				}
			}
			if temp, _ := filepath.Glob(filepath.Join(active, ".zte-hot-*")); len(temp) != 0 {
				t.Fatalf("transaction left backups behind: %v", temp)
			}
		})
	}
}

func TestModuleHotUpdateRechecksStagedFileDigestBeforeStopping(t *testing.T) {
	active, staged, status := hotUpdateFixture(t)
	if err := os.WriteFile(filepath.Join(staged, "web/index.html"), []byte("different"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := applyStagedConsole(active, staged, 79, status, moduleHotRuntime{}); err == nil {
		t.Fatal("a changed staged payload was used without verification")
	}
}

func TestModuleHotUpdateRequiresConfirmationAndMatchingTarget(t *testing.T) {
	active, staged, status := hotUpdateFixture(t)
	u := moduleUpdater{installed: status.From, staged: staged, hotModule: active,
		state: filepath.Join(t.TempDir(), "module-update.json")}
	u.markHotCandidate(status.Target)
	view, err := u.route(object{}, nil)
	if err != nil || view["hotReady"] != true {
		t.Fatalf("eligible staged release not visible: %v %v", view, err)
	}
	for _, input := range []object{
		{"action": "apply", "versionCode": status.Target.VersionCode},
		{"action": "apply", "confirmed": true, "versionCode": status.From.VersionCode},
	} {
		if _, err := u.route(input, nil); err == nil {
			t.Fatalf("server accepted unconfirmed or mismatched update: %v", input)
		}
	}
}

func TestModuleHotUpdateStopsOnlyOwnedProcess(t *testing.T) {
	if runtime.GOOS != "android" && runtime.GOOS != "linux" {
		t.Skip("requires Android or Linux process metadata")
	}
	name, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(name, "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	wrong, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := stopHotConsole(cmd.Process.Pid, wrong); err == nil {
		t.Fatal("an unrelated process was accepted")
	}
	if err := stopHotConsole(cmd.Process.Pid, binary); err != nil {
		t.Fatal(err)
	}
	<-done
}

func TestModuleHotUpdateHealthIsLocalAndRequiresAssets(t *testing.T) {
	ui := &webUI{assets: t.TempDir(), moduleUpdate: &moduleUpdater{installed: moduleVersion{Version: "2.12.0", VersionCode: 464}}}
	req := httptest.NewRequest(http.MethodGet, hotHealthPath, nil)
	res := httptest.NewRecorder()
	ui.ServeHTTP(res, req)
	if res.Code != http.StatusNotFound {
		t.Fatalf("non-local health request returned %d", res.Code)
	}
	req.RemoteAddr = "127.0.0.1:54321"
	res = httptest.NewRecorder()
	ui.ServeHTTP(res, req)
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing console assets passed health check: %d", res.Code)
	}
	if err := os.WriteFile(filepath.Join(ui.assets, "index.html"), []byte("<main>Console</main>"), 0644); err != nil {
		t.Fatal(err)
	}
	res = httptest.NewRecorder()
	ui.ServeHTTP(res, req)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"versionCode":464`) {
		t.Fatalf("ready console failed health check: %d %s", res.Code, res.Body.String())
	}
}
