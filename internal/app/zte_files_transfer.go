package app

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"strings"
	"time"
)

// Build a bounded manifest before starting a ZIP response or a recursive copy.
// Refuse a tree containing unsupported entries instead of silently losing files.
type zteTransfer struct {
	src, name string
	info      fs.FileInfo
}

func zteManifest(ctx context.Context, root *os.Root, paths []string) ([]zteTransfer, error) {
	entries := []zteTransfer{}
	seen := map[string]bool{}
	for _, p := range paths {
		if !zteValidPath(p) || seen[path.Base(p)] {
			return nil, errZTEPath
		}
		seen[path.Base(p)] = true
		if _, err := zteStat(root, p); err != nil {
			return nil, err
		}
		err := fs.WalkDir(root.FS(), p, func(src string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if len(entries) >= 10000 || strings.Count(src, "/") > 64 {
				return errZTELimit
			}
			if !zteValidPath(src) {
				return errZTEPath
			}
			info, err := zteStat(root, src)
			if err != nil {
				return err
			}
			entries = append(entries, zteTransfer{src, path.Base(p) + strings.TrimPrefix(src, p), info})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return entries, nil
}
func (e zteTransfer) stream(ctx context.Context, root *os.Root, out io.Writer, check func(int64) error) error {
	f, err := zteOpen(root, e.src, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(info, e.info) || info.Size() != e.info.Size() {
		return errZTEChanged
	}
	for left := info.Size(); left > 0; {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if check != nil {
			if err := check(left); err != nil {
				return err
			}
		}
		n, err := io.CopyN(out, f, min(left, 4<<20))
		if err != nil {
			return err
		}
		left -= n
	}
	return nil
}
func (m *zteFiles) copyTree(ctx context.Context, root *os.Root, p, dst string) error {
	if _, err := root.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			err = fs.ErrExist
		}
		return err
	}
	entries, err := zteManifest(ctx, root, []string{p})
	if err != nil {
		return err
	}
	space, err := m.capacity(root)
	if err != nil {
		return err
	}
	var need int64
	for _, e := range entries {
		need, err = space.add(need, e.info.Size(), 0)
		if err != nil {
			return err
		}
	}
	if err = space.check(need); err != nil {
		return err
	}
	tmp := path.Join(path.Dir(dst), ztePart+zteID())
	for i, e := range entries {
		target := tmp + strings.TrimPrefix(e.src, p)
		if e.info.IsDir() {
			if err = root.Mkdir(target, 0777); err != nil {
				return err
			}
			if i == 0 {
				defer root.RemoveAll(tmp)
			}
			continue
		}
		f, err := zteOpen(root, target, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		if err != nil {
			return err
		}
		if i == 0 {
			defer root.Remove(tmp)
		}
		err = e.stream(ctx, root, f, func(left int64) error { return m.checkWrite(root, left, 0) })
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return zteMove(root, tmp, dst)
}

var zteMedia = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".png": "image/png", ".webp": "image/webp", ".avif": "image/avif",
	".mp4": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime", ".m4v": "video/mp4",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".flac": "audio/flac", ".wav": "audio/wav", ".ogg": "audio/ogg",
}

func (u *webUI) serveZTEContent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, 405, "仅支持读取")
		return
	}
	origin, site := r.Header.Get("Origin"), r.Header.Get("Sec-Fetch-Site")
	if u.stock.zte == nil || (origin != "" && origin != "http://"+r.Host) || (site != "" && site != "none" && site != "same-origin") {
		writeError(w, 403, "请从控制台访问文件")
		return
	}
	if _, ok := u.authorize(w, r, sessionMarker); !ok {
		return
	}
	q := r.URL.Query()
	root, err := u.files.open(q.Get("root"))
	if err != nil {
		zteFileError(w, err)
		return
	}
	defer root.Close()
	paths := q["path"]
	if len(paths) == 0 || len(paths) > 100 {
		zteFileError(w, errZTELimit)
		return
	}
	header := w.Header()
	header.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	header.Set("Cross-Origin-Resource-Policy", "same-origin")
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(6 * time.Hour))
	if q.Get("zip") == "1" {
		entries, err := zteManifest(r.Context(), root, paths)
		if err != nil {
			zteFileError(w, err)
			return
		}
		header.Set("Content-Type", "application/zip")
		header.Set("Content-Disposition", "attachment; filename=ZTE-files.zip")
		if r.Method == http.MethodHead {
			return
		}
		writer := zip.NewWriter(w)
		for _, e := range entries {
			h, err := zip.FileInfoHeader(e.info)
			if err != nil {
				panic(http.ErrAbortHandler)
			}
			h.Name = e.name
			if e.info.IsDir() {
				h.Name += "/"
			}
			out, err := writer.CreateHeader(h)
			if err != nil || !e.info.IsDir() && e.stream(r.Context(), root, out, nil) != nil {
				panic(http.ErrAbortHandler)
			}
		}
		if writer.Close() != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	p := paths[0]
	if len(paths) != 1 || !zteValidPath(p) {
		zteFileError(w, errZTEPath)
		return
	}
	info, err := zteStat(root, p)
	if err != nil {
		zteFileError(w, err)
		return
	}
	if info.IsDir() {
		zteFileError(w, errZTEPath)
		return
	}
	f, err := zteOpen(root, p, os.O_RDONLY)
	if err != nil {
		zteFileError(w, err)
		return
	}
	defer f.Close()
	kind, disposition := "application/octet-stream", "attachment"
	if q.Get("preview") == "1" {
		kind = zteMedia[strings.ToLower(path.Ext(p))]
		if kind == "" {
			zteFileError(w, errZTEPath)
			return
		}
		disposition = "inline"
	}
	header.Set("Content-Type", kind)
	header.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": path.Base(p)}))
	http.ServeContent(w, r, path.Base(p), info.ModTime(), f)
}
