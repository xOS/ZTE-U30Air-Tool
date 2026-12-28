package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"hash/crc32"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func zteTestVolume(dir string) func() []zteVolume {
	return func() []zteVolume { return []zteVolume{{"test", "ZTE", dir}} }
}
func TestZTEFileLifecycle(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	zteCheckFiles(t, dir)
}
func zteCheckFiles(t *testing.T, dir string) {
	m := zteFiles{volumes: zteTestVolume(dir)}
	run := func(action, p string, in object, want error) object {
		t.Helper()
		if in == nil {
			in = object{}
		}
		in["root"], in["path"], in["action"] = "test", p, action
		v, err := m.run(context.Background(), in)
		if !errors.Is(err, want) {
			t.Fatalf("%s %s: got %v, want %v", action, p, err, want)
		}
		return v
	}
	if len(run("volumes", "", nil, nil)["items"].([]object)) != 1 {
		t.Fatal("volume unavailable")
	}
	run("mkdir", "ZTE", nil, nil)
	p := "ZTE/备忘录.txt"
	upload := object{"id": zteID(), "size": "6", "offset": "0", "data": "YWJj"}
	run("upload", p, upload, nil)
	if len(run("list", "ZTE", nil, nil)["items"].([]object)) != 0 {
		t.Fatal("partial exposed")
	}
	got := run("resume", p, upload, nil)
	if got["offset"] != int64(3) || got["crc"] != crc32.ChecksumIEEE([]byte("abc")) {
		t.Fatal(got)
	}
	upload["offset"] = "2"
	run("upload", p, upload, errZTEChanged)
	upload["offset"], upload["data"] = "3", base64.StdEncoding.EncodeToString([]byte("def"))
	run("upload", p, upload, nil)
	run("upload", p, upload, fs.ErrExist)
	row := run("read", p, nil, nil)
	if row["text"] != "abcdef" {
		t.Fatal("wrong content")
	}
	row["text"] = "ZTE 内容"
	run("save", p, row, nil)
	run("save", p, row, errZTEChanged)
	row = run("read", p, nil, nil)
	row["target"] = "ZTE/新名称.txt"
	run("move", p, row, nil)
	folder := run("list", "", nil, nil)["items"].([]object)[0]
	folder["target"] = "ZTE2"
	run("copy", "ZTE", folder, nil)
	run("copy", "ZTE", folder, fs.ErrExist)
	if run("read", "ZTE2/新名称.txt", nil, nil)["text"] != "ZTE 内容" {
		t.Fatal("copy mismatch")
	}
	folder["confirmed"] = true
	run("delete", "ZTE", folder, nil)
	item := run("bin", "", nil, nil)["items"].([]object)[0]
	run("restore", "", item, nil)
	folder = run("list", "", nil, nil)["items"].([]object)[0]
	folder["confirmed"] = true
	run("delete", folder["name"].(string), folder, nil)
	item = run("bin", "", nil, nil)["items"].([]object)[0]
	item["confirmed"] = true
	run("purge", "", item, nil)
	if len(run("bin", "", nil, nil)["items"].([]object)) != 0 {
		t.Fatal("purge failed")
	}
}
func TestZTEFileBoundary(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err = os.WriteFile(filepath.Join(outside, "ZTE"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err = os.Link(filepath.Join(outside, "ZTE"), filepath.Join(dir, "hard")); err != nil {
		t.Fatal(err)
	}
	m := zteFiles{volumes: zteTestVolume(dir)}
	for _, name := range []string{"", "/data", "..", "../ZTE", "a/../../ZTE", "a//b", "a\\b", "link/ZTE", "hard", ".zte-recycle", "x/.ZTE-part-test"} {
		for _, action := range []string{"read", "mkdir", "delete", "save", "move"} {
			if _, err = m.run(t.Context(), object{"root": "test", "action": action, "path": name, "confirmed": true}); err == nil {
				t.Errorf("allowed %s %q", action, name)
			}
		}
	}
	if _, err = m.open("/"); err == nil {
		t.Fatal("untrusted volume")
	}
}
func TestZTEFileHTTP(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ui := webUI{stock: stockAPI{zte: &zteAPI{}}, sessions: webSessions{path: filepath.Join(t.TempDir(), "sessions.json"), seal: true}}
	ui.files.volumes = zteTestVolume(dir)
	token, err := ui.sessions.create("ZTE-test", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"ZTE.mp4", "ZTE.html"} {
		if err = os.WriteFile(filepath.Join(dir, p), []byte("ZTE content"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	get := func(query string, auth bool, site, byteRange string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "http://127.0.0.1:8899/v1/zte-files/content?root=test&"+query, nil)
		if auth {
			r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		}
		r.Header.Set("Sec-Fetch-Site", site)
		r.Header.Set("Range", byteRange)
		w := httptest.NewRecorder()
		ui.ServeHTTP(w, r)
		return w
	}
	if w := get("path=ZTE.mp4", false, "", ""); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := get("path=ZTE.mp4", true, "cross-site", ""); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w := get("path=ZTE.html&preview=1", true, "", ""); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := get("path=ZTE.html", true, "", ""); !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatal("active content")
	}
	if w := get("path=ZTE.mp4&preview=1", true, "same-origin", "bytes=0-2"); w.Code != 206 || w.Body.String() != "ZTE" {
		t.Fatal(w.Code, w.Body.String())
	}
	w := get("path=ZTE.mp4&path=ZTE.html&zip=1", true, "", "")
	z, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil || len(z.File) != 2 {
		t.Fatal("invalid ZIP", err)
	}
	for _, e := range z.File {
		f, err := e.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(f)
		f.Close()
		if err != nil || string(b) != "ZTE content" {
			t.Fatal("data mismatch")
		}
	}
}

func TestZTEFileSpace(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const block = 4096
	space := zteSpace{block: block, total: 20 << 30, reserve: 512 << 20}
	space.free = space.reserve + 4*block
	m := zteFiles{volumes: zteTestVolume(dir), measure: func(*os.Root) (zteSpace, error) { return space, nil }}
	var short *zteSpaceError
	entry := object{"size": "8192", "offset": "0"}
	batch := object{"action": "plan", "root": "test", "files": []any{entry, entry}}
	if _, err = m.run(t.Context(), batch); !errors.As(err, &short) || short.need != 6*block || short.usable != 4*block {
		t.Fatal("batch size", err)
	}
	entry["offset"] = "4096"
	if v, err := m.run(t.Context(), batch); err != nil || v["need"] != int64(4*block) {
		t.Fatal("resume size", v, err)
	}
	for _, bad := range []string{"-1", "8193", "9223372036854775807"} {
		entry["offset"] = bad
		if _, err = m.run(t.Context(), batch); err == nil {
			t.Fatal("accepted invalid offset", bad)
		}
	}
	space.fat = true
	if _, err = space.add(0, 1<<32, 0); err == nil {
		t.Fatal("accepted 4 GiB FAT32 file")
	}
	space.fat = false
	upload := object{"action": "upload", "path": "ZTE.txt", "root": "test", "id": zteID(), "offset": "0", "size": "999999999", "data": "YWJj"}
	if _, err = m.run(t.Context(), upload); !errors.As(err, &short) {
		t.Fatal("oversized upload", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatal("wrote before capacity check")
	}
	upload["size"] = "6"
	if _, err = m.run(t.Context(), upload); err != nil {
		t.Fatal(err)
	}
	space.free = space.reserve
	upload["offset"] = "3"
	if _, err = m.run(t.Context(), upload); !errors.As(err, &short) {
		t.Fatal("concurrent space loss", err)
	}
	w := httptest.NewRecorder()
	zteFileError(w, err)
	if w.Code != 507 || !strings.Contains(w.Body.String(), "尚缺") {
		t.Fatal(w.Code, w.Body.String())
	}
	v, err := m.run(t.Context(), object{"root": "test", "action": "list"})
	if err != nil {
		t.Fatal(err)
	}
	part := v["parts"].([]object)[0]
	if part["size"] != int64(3) {
		t.Fatal(part)
	}
	discard := object{"root": "test", "action": "discard", "id": part["name"], "revision": part["revision"], "confirmed": true}
	if _, err = m.run(t.Context(), discard); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatal("discard failed")
	}
}
