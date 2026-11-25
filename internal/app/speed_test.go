package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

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
