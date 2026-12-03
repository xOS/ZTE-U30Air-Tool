package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRateUplinks(t *testing.T) {
	for _, tt := range []struct {
		name, ipv4, ipv6, tether string
		want                     []string
	}{
		{"dual stack", "1.1.1.1 dev sipa_eth0 table sipa_eth0", "::1 via fe80::1 dev sipa_eth0", "", []string{"sipa_eth0"}},
		{"CLAT", "1.1.1.1 dev v4-wlan1 table 101", "::1 dev wlan1 table wlan1", "", []string{"wlan1"}},
		{"split routes", "1.1.1.1 dev wlan1", "::1 dev sipa_eth3", "", []string{"sipa_eth3", "wlan1"}},
		{"tether fallback", "1.1.1.1 dev tun0", "::1 dev tailscale0", "    Current upstream interface(s): [sipa_eth1, v4-sipa_eth1]", []string{"sipa_eth1"}},
		{"no uplink", "1.1.1.1 dev dummy0", "::1 dev br0", "", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			run := func(_ context.Context, path string, args ...string) ([]byte, error) {
				switch {
				case path == "/system/bin/ip" && args[0] == "-4":
					return []byte(tt.ipv4), nil
				case path == "/system/bin/ip" && args[0] == "-6":
					return []byte(tt.ipv6), nil
				case path == "/system/bin/dumpsys":
					return []byte(tt.tether), nil
				default:
					return nil, errors.New("unexpected command")
				}
			}
			if got := rateUplinks(t.Context(), run); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("uplinks = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNetworkRatesByteDeltas(t *testing.T) {
	links := []string{"sipa_eth0"}
	const counters = `
       br0: 900000 1 0 0 0 0 0 0 1000000 1 0 0 0 0 0 0
 sipa_eth0: 4294967300 10 0 0 0 0 0 0 230000 11 0 0 0 0 0 0
sipa_dummy0: 4294967300 10 0 0 0 0 0 0 42 1 0 0 0 0 0 0
`
	initial := readInterfaceOctets(counters, links)
	want := map[string]interfaceOctets{"sipa_eth0": {4294967300, 230000}}
	if !reflect.DeepEqual(initial, want) {
		t.Fatalf("counters = %v, want %v", initial, want)
	}
	m := networkRateMonitor{uplinks: links}
	now := time.Now()
	unknown := func(reading object) {
		t.Helper()
		if _, ok := reading["download"]; ok {
			t.Fatalf("expected unavailable rate, got %v", reading)
		}
	}
	unknown(m.update(initial, now))
	next := map[string]interfaceOctets{"sipa_eth0": {4295342300, 248750}}
	now = now.Add(1500 * time.Millisecond)
	rate := m.update(next, now)
	if rate["download"] != float64(2000) || rate["upload"] != float64(100) || rate["intervalMs"] != int64(1500) {
		t.Fatalf("bad rates over 1.5 seconds: %v", rate)
	}
	now = now.Add(time.Second)
	if idle := m.update(next, now); idle["download"] != float64(0) || idle["upload"] != float64(0) {
		t.Fatalf("unchanged counters should report zero: %v", idle)
	}
	now = now.Add(time.Second)
	unknown(m.update(initial, now)) // Interface counters reset.
	now = now.Add(10 * time.Second)
	unknown(m.update(next, now)) // The previous sample expired while the page was hidden.
	m.setUplinks([]string{"wlan1"})
	now = now.Add(time.Second)
	unknown(m.update(map[string]interfaceOctets{"wlan1": {100, 100}}, now))
}

func TestSpeedRoutesKeepJSONAndSupportBoundedBinarySamples(t *testing.T) {
	ui := &webUI{sessions: webSessions{path: filepath.Join(t.TempDir(), "sessions.json")}}
	ui.cacheFactoryPassword("fixture")
	token, err := ui.sessions.create("fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	send := func(path, contentType string, body io.Reader, authenticated bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8899/v1/speed/"+path, body)
		req.Header.Set("Content-Type", contentType)
		if authenticated {
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		}
		w := httptest.NewRecorder()
		ui.ServeHTTP(w, req)
		return w
	}
	legacy := send("download", "application/json", strings.NewReader(`{"password":"fixture"}`), false)
	if legacy.Code != http.StatusOK || legacy.Body.Len() != speedDownloadBytes {
		t.Fatalf("default download: %d, %d bytes", legacy.Code, legacy.Body.Len())
	}
	sampleSize := (2 << 20) + 7
	download := send("download", "application/json", strings.NewReader(`{"password":"fixture","bytes":2097159}`), false)
	if download.Code != http.StatusOK || download.Body.Len() != sampleSize {
		t.Fatalf("custom download: %d, %d bytes", download.Code, download.Body.Len())
	}
	if w := send("download", "application/json", strings.NewReader(`{"password":"fixture","bytes":16777217}`), false); w.Code != http.StatusBadRequest {
		t.Fatalf("oversized download returned %d", w.Code)
	}
	body := bytes.NewReader(download.Body.Bytes())
	stream := send("upload", "application/octet-stream", body, true)
	var sample struct {
		Bytes      int     `json:"bytes"`
		DurationMs float64 `json:"durationMs"`
	}
	if err := json.Unmarshal(stream.Body.Bytes(), &sample); err != nil ||
		stream.Code != http.StatusOK || sample.Bytes != sampleSize || sample.DurationMs <= 0 {
		t.Fatalf("binary upload: %d, %v, %v", stream.Code, sample, err)
	}
	if w := send("upload", "application/octet-stream", strings.NewReader("bytes"), false); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated binary upload returned %d", w.Code)
	}
	if w := send("upload", "application/octet-stream", strings.NewReader(""), true); w.Code != http.StatusBadRequest {
		t.Fatalf("empty binary upload returned %d", w.Code)
	}
	legacy = send("upload", "application/json", strings.NewReader(`{"password":"fixture","payload":"YWJj"}`), false)
	if legacy.Code != http.StatusOK || !strings.Contains(legacy.Body.String(), `"bytes":3`) {
		t.Fatalf("legacy upload: %d, %s", legacy.Code, legacy.Body)
	}
}

func TestInternetSpeedMeasuresRemoteTrafficAndReportsPartialResults(t *testing.T) {
	var downloaded, uploaded atomic.Int64
	var failUpload atomic.Bool
	chunk := make([]byte, 32<<10)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size, err := strconv.Atoi(r.URL.Query().Get("bytes"))
		if err != nil || size < 0 {
			t.Errorf("invalid sample request: %v", r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/__down" && size <= internetDownloadMax:
			w.Header().Set("Content-Length", strconv.Itoa(size))
			_, _ = io.Copy(w, &internetUploadSample{block: chunk, remaining: size})
			downloaded.Add(int64(size))
		case r.Method == http.MethodPost && r.URL.Path == "/__up" && size <= internetUploadMax:
			n, err := io.Copy(io.Discard, r.Body)
			if err != nil || n != int64(size) || n != r.ContentLength {
				t.Errorf("incomplete upload: got %d of %d (%v)", n, size, err)
			}
			uploaded.Add(n)
			if failUpload.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		default:
			t.Errorf("unexpected measurement request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	target := internetSpeedServer{"Cloudflare", server.URL, "/__down", "/__down", "/__up", 1}
	for _, fail := range []bool{false, true} {
		failUpload.Store(fail)
		view, err := measureInternetSpeed(t.Context(), server.Client(), target)
		if err != nil || view["latencyMs"] == nil || view["downloadMbps"] == nil {
			t.Fatalf("download result and latency were lost: %v (%v)", view, err)
		}
		if fail && (view["uploadMbps"] != nil || !strings.Contains(stockText(view, "uploadError"), "503")) {
			t.Fatalf("upload failure was not reported independently: %v", view)
		}
		if !fail && (view["uploadMbps"] == nil || downloaded.Load() <= 1<<20 || uploaded.Load() <= 512<<10) {
			t.Fatalf("internet test did not transfer samples in both directions: %v", view)
		}
	}
}

func TestInternetSpeedMeasuresReceivedBytesWhenDownloadTimesOut(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/__up" {
			_, _ = io.Copy(io.Discard, r.Body)
			return
		}
		size, _ := strconv.Atoi(r.URL.Query().Get("bytes"))
		w.Header().Set("Content-Length", strconv.Itoa(size))
		if size > 0 {
			_, _ = w.Write(make([]byte, 48<<10))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	defer server.Close()
	client := server.Client()
	client.Timeout = 1200 * time.Millisecond
	target := internetSpeedServer{"Cloudflare", server.URL, "/__down", "/__down", "/__up", 1}
	view, err := measureInternetSpeed(t.Context(), client, target)
	rate, ok := view["downloadMbps"].(float64)
	if err != nil || !ok || rate <= 0 || rate >= 1 || view["downloadNote"] != "按限时样本计算" {
		t.Fatalf("slow download did not report measured bytes: %v (%v)", view, err)
	}
}

func TestInternetSpeedUsesLibreSpeedWholeMiBDownloads(t *testing.T) {
	const unit = 1 << 20
	var downloaded, uploaded atomic.Int64
	chunk := make([]byte, 32<<10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("r") == "" {
			t.Error("missing LibreSpeed cache-busting query")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/backend/garbage.php":
			units, err := strconv.Atoi(r.URL.Query().Get("ckSize"))
			if err != nil || units < 1 || units > internetDownloadMax/unit {
				t.Errorf("invalid LibreSpeed sample size: %s", r.URL)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(units*unit))
			n, _ := io.Copy(w, &internetUploadSample{block: chunk, remaining: units * unit})
			downloaded.Add(n)
		case r.Method == http.MethodPost && r.URL.Path == "/backend/empty.php":
			n, _ := io.Copy(io.Discard, r.Body)
			uploaded.Add(n)
		case r.Method == http.MethodGet && r.URL.Path == "/backend/empty.php":
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	target := internetSpeedServer{"齐鲁工业大学", server.URL, "/backend/empty.php", "/backend/garbage.php", "/backend/empty.php", unit}
	view, err := measureInternetSpeed(t.Context(), server.Client(), target)
	if err != nil || view["target"] != target.name || view["latencyMs"] == nil || view["downloadMbps"] == nil || view["uploadMbps"] == nil || downloaded.Load() < unit || uploaded.Load() < 256<<10 {
		t.Fatalf("LibreSpeed did not measure both directions: %v (%v)", view, err)
	}
}
