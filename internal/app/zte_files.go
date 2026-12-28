package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// The B14 Samba configuration is writable. Never use it or a client-supplied
// absolute path as the authority for a privileged file operation.
type zteVolume struct{ id, label, dir string }
type zteFiles struct {
	mu      sync.Mutex
	volumes func() []zteVolume
	measure func(*os.Root) (zteSpace, error)
}

var zteVolumeName = regexp.MustCompile("^[A-Fa-f0-9]{4,8}(-[A-Fa-f0-9]{4}){1,3}(-[A-Fa-f0-9]{12})?$")

func (m *zteFiles) roots() []zteVolume {
	if m.volumes != nil {
		return m.volumes()
	}
	roots := []zteVolume{{"share", "U30 Air", "/data/SAMBA_SHARE"}, {"dcim", "internal_storage · DCIM", "/storage/emulated/0/DCIM"}}
	mounts, _ := os.ReadFile("/proc/self/mountinfo")
	for line := range strings.SplitSeq(string(mounts), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[3] != "/" {
			continue
		}
		name, ok := strings.CutPrefix(fields[4], "/mnt/media_rw/")
		if ok && zteVolumeName.MatchString(name) {
			roots = append(roots, zteVolume{"usb-" + name, "外置存储 · " + name, fields[4]})
		}
	}
	return roots
}

var (
	errZTEPath    = errors.New("无效的共享路径、名称或文件类型")
	errZTEChanged = errors.New("文件已改变，请刷新后重试")
	errZTELimit   = errors.New("文件数量或目录层级超出限制")
)

const (
	zteBin       = ".zte-recycle"
	ztePart      = ".zte-part-"
	zteTextLimit = 512 << 10
)

func zteFileError(w http.ResponseWriter, err error) {
	code, message := 400, "无法访问共享文件，请检查存储状态和读写权限"
	var pe *os.PathError
	var short *zteSpaceError
	switch {
	case errors.Is(err, fs.ErrExist):
		code, message = 409, "已存在同名项目，请换一个名称"
	case errors.Is(err, fs.ErrNotExist):
		code, message = 404, "文件或目录已不存在，请刷新"
	case errors.As(err, &short):
		code, message = 507, short.Error()
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		code, message = 507, "存储空间不足"
	case errors.Is(err, errZTEChanged):
		code, message = 409, errZTEChanged.Error()
	case errors.Is(err, errZTEPath), errors.Is(err, errZTELimit):
		message = err.Error()
	case !errors.As(err, &pe):
		var n syscall.Errno
		var link *os.LinkError
		if !errors.As(err, &n) && !errors.As(err, &link) {
			message = err.Error()
		}
	}
	writeError(w, code, message)
}

func (m *zteFiles) open(id string) (*os.Root, error) {
	for _, v := range m.roots() {
		if v.id != id {
			continue
		}
		// Open from / so a replaced DCIM or share symlink cannot select another root.
		base, err := os.OpenRoot("/")
		if err != nil {
			return nil, err
		}
		defer base.Close()
		name := strings.TrimPrefix(v.dir, "/")
		expected, err := zteStat(base, name)
		if err != nil {
			return nil, err
		}
		root, err := base.OpenRoot(name)
		if err != nil {
			return nil, err
		}
		if actual, err := root.Stat("."); err != nil || !os.SameFile(expected, actual) {
			root.Close()
			return nil, errZTEPath
		}
		return root, nil
	}
	return nil, errZTEPath
}

func zteValidPath(p string) bool {
	if p == "." || !fs.ValidPath(p) || len(p) > 3072 || strings.ContainsAny(p, "\\:") || strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return false
	}
	for s := range strings.SplitSeq(strings.ToLower(p), "/") {
		if len(s) > 255 || s == zteBin || strings.HasPrefix(s, ztePart) || strings.TrimRight(s, " .") == "" {
			return false
		}
	}
	return true
}

// os.Root confines all lookups, including during concurrent SMB renames.
// Hide links, device nodes and multiply linked regular files as well.
func zteRegular(info fs.FileInfo) bool {
	return info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Nlink == 1
}
func zteStat(root *os.Root, p string) (fs.FileInfo, error) {
	var info fs.FileInfo
	for i := 0; i <= len(p); i++ {
		if i != len(p) && p[i] != '/' {
			continue
		}
		var err error
		info, err = root.Lstat(p[:i])
		if err != nil {
			return nil, err
		}
		if !info.IsDir() && (i < len(p) || !zteRegular(info)) {
			return nil, errZTEPath
		}
	}
	return info, nil
}
func zteOpen(root *os.Root, p string, flags int) (*os.File, error) {
	f, err := root.OpenFile(p, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0666)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !zteRegular(info) {
		f.Close()
		return nil, errZTEPath
	}
	return f, nil
}
func zteRead(root *os.Root, p string, max int64) ([]byte, error) {
	f, err := zteOpen(root, p, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if int64(len(b)) > max || !utf8.Valid(b) || strings.ContainsRune(string(b), 0) {
		return nil, errors.New("仅支持 512 KiB 以内的 UTF-8 文本")
	}
	return b, err
}
func zteID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
func zteValidID(id string) bool { _, err := hex.DecodeString(id); return len(id) == 32 && err == nil }
func zteEntry(name string, info fs.FileInfo) object {
	return object{"name": name, "dir": info.IsDir(), "size": info.Size(), "modified": info.ModTime().UnixMilli(), "revision": fmt.Sprintf("%d-%d-%d", info.Sys().(*syscall.Stat_t).Ino, info.Size(), info.ModTime().UnixNano())}
}
func zteList(root *os.Root, p string, trash bool) (object, error) {
	if trash {
		p = zteBin
	}
	info, err := zteStat(root, p)
	rows := []object{}
	parts := []object{}
	if trash && errors.Is(err, fs.ErrNotExist) {
		return object{"items": rows}, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errZTEPath
	}
	dir, err := root.Open(p)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(20001)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if len(names) > 20000 {
		return nil, errZTELimit
	}
	for _, name := range names {
		if id, ok := strings.CutPrefix(name, ztePart+"upload-"); ok && !trash && zteValidID(id) {
			if st, err := zteStat(root, path.Join(p, name)); err == nil && zteRegular(st) {
				parts = append(parts, zteEntry(id, st))
			}
		}
		if !zteValidPath(name) {
			continue
		}
		item := path.Join(p, name)
		if trash {
			if !zteValidID(name) {
				continue
			}
			item += "/item"
		}
		st, err := zteStat(root, item)
		if err != nil {
			continue
		}
		row := zteEntry(name, st)
		if trash {
			src, err := zteRead(root, path.Join(p, name, "source"), 3072)
			if err != nil || !zteValidPath(string(src)) {
				continue
			}
			row["id"], row["name"], row["original"] = name, path.Base(string(src)), string(src)
		}
		rows = append(rows, row)
	}
	return object{"items": rows, "parts": parts}, nil
}

func zteWriteNew(root *os.Root, p string, b []byte) error {
	f, err := zteOpen(root, p, os.O_CREATE|os.O_WRONLY|os.O_EXCL)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Close())
}

// Open both parents beneath the share and fail atomically on name conflicts,
// including files created by a Samba client after the UI listed the directory.
func zteMove(root *os.Root, src, dst string) error {
	a, err := root.OpenFile(path.Dir(src), unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer a.Close()
	b, err := root.OpenFile(path.Dir(dst), unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer b.Close()
	return zteRenameExclusive(int(a.Fd()), path.Base(src), int(b.Fd()), path.Base(dst))
}
func zteRecycle(root *os.Root, p string) error {
	if err := root.Mkdir(zteBin, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if _, err := zteStat(root, zteBin); err != nil {
		return err
	}
	folder := zteBin + "/" + zteID()
	if err := root.Mkdir(folder, 0700); err != nil {
		return err
	}
	if err := zteWriteNew(root, folder+"/source", []byte(p)); err != nil {
		_ = root.Remove(folder)
		return err
	}
	if err := zteMove(root, p, folder+"/item"); err != nil {
		_ = root.Remove(folder + "/source")
		_ = root.Remove(folder)
		return err
	}
	return nil
}
func zteRecover(root *os.Root, id string, purge bool) error {
	if !zteValidID(id) {
		return errZTEPath
	}
	folder := zteBin + "/" + id
	if _, err := zteStat(root, folder+"/item"); err != nil {
		return err
	}
	src, err := zteRead(root, folder+"/source", 3072)
	if err != nil || !zteValidPath(string(src)) {
		return errZTEPath
	}
	if purge {
		err = root.RemoveAll(folder + "/item")
	} else {
		if _, err = zteStat(root, path.Dir(string(src))); err != nil {
			return err
		}
		err = zteMove(root, folder+"/item", string(src))
	}
	if err != nil {
		return err
	}
	_ = root.Remove(folder + "/source")
	return root.Remove(folder)
}

func (m *zteFiles) run(ctx context.Context, in object) (object, error) {
	get := func(k string) string { s, _ := in[k].(string); return s }
	action := get("action")
	if action == "volumes" {
		items := []object{}
		for _, v := range m.roots() {
			root, err := m.open(v.id)
			if err != nil {
				continue
			}
			space, err := m.capacity(root)
			root.Close()
			if err == nil {
				item := space.describe()
				item["id"], item["label"] = v.id, v.label
				items = append(items, item)
			}
		}
		return object{"items": items}, nil
	}
	root, err := m.open(get("root"))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if action == "plan" {
		return m.plan(root, in)
	}
	p := get("path")
	if action == "list" || action == "bin" {
		if p == "" {
			p = "."
		} else if !zteValidPath(p) {
			return nil, errZTEPath
		}
		data, err := zteList(root, p, action == "bin")
		if err == nil {
			if space, e := m.capacity(root); e == nil {
				data["space"] = space.describe()
			}
		}
		return data, err
	}
	if !m.mu.TryLock() {
		return nil, errors.New("正在处理其他文件，请稍后重试")
	}
	defer m.mu.Unlock()
	ok := object{"ok": true}
	if action == "discard" {
		if (p != "" && !zteValidPath(p)) || !zteValidID(get("id")) || in["confirmed"] != true {
			return nil, errZTEPath
		}
		tmp := path.Join(p, ztePart+"upload-"+get("id"))
		st, err := zteStat(root, tmp)
		if err != nil || !zteRegular(st) || zteEntry("", st)["revision"] != get("revision") {
			return nil, errZTEChanged
		}
		return ok, root.Remove(tmp)
	}
	if action == "restore" || action == "purge" {
		if action == "purge" && in["confirmed"] != true {
			return nil, errors.New("请确认永久删除")
		}
		return ok, zteRecover(root, get("id"), action == "purge")
	}
	if !zteValidPath(p) {
		return nil, errZTEPath
	}
	if _, err = zteStat(root, path.Dir(p)); err != nil {
		return nil, err
	}
	if action == "mkdir" {
		if err = m.checkWrite(root, 0, 0); err != nil {
			return nil, err
		}
		return ok, root.Mkdir(p, 0777)
	}
	if action == "upload" || action == "resume" || action == "cancel" {
		return m.upload(root, p, action, get)
	}
	info, err := zteStat(root, p)
	if err != nil {
		return nil, err
	}
	row := zteEntry(path.Base(p), info)
	if action == "read" {
		b, err := zteRead(root, p, zteTextLimit)
		row["text"] = string(b)
		return row, err
	}
	if get("revision") != row["revision"] {
		return nil, errZTEChanged
	}
	switch action {
	case "delete":
		if in["confirmed"] != true {
			return nil, errors.New("请确认移入回收站")
		}
		return ok, zteRecycle(root, p)
	case "move", "copy":
		dst := get("target")
		if !zteValidPath(dst) || strings.HasPrefix(strings.ToLower(dst)+"/", strings.ToLower(p)+"/") {
			return nil, errZTEPath
		}
		if _, err = zteStat(root, path.Dir(dst)); err != nil {
			return nil, err
		}
		if action == "move" {
			return ok, zteMove(root, p, dst)
		}
		return ok, m.copyTree(ctx, root, p, dst)
	case "save":
		body, valid := in["text"].(string)
		if !valid || len(body) > zteTextLimit || strings.ContainsRune(body, 0) {
			return nil, errors.New("仅支持 512 KiB 以内的 UTF-8 文本")
		}
		if _, err = zteRead(root, p, zteTextLimit); err != nil {
			return nil, err
		}
		if err = m.checkWrite(root, int64(len(body)), 0); err != nil {
			return nil, err
		}
		tmp := path.Join(path.Dir(p), ztePart+zteID())
		if err = zteWriteNew(root, tmp, []byte(body)); err != nil {
			return nil, err
		}
		defer root.Remove(tmp)
		current, err := zteStat(root, p)
		if err != nil || zteEntry("", current)["revision"] != row["revision"] {
			return nil, errZTEChanged
		}
		return ok, root.Rename(tmp, p)
	}
	return nil, errors.New("未知文件操作")
}

func (m *zteFiles) upload(root *os.Root, p, action string, get func(string) string) (object, error) {
	size, err := strconv.ParseInt(get("size"), 10, 64)
	if err != nil || size < 0 || !zteValidID(get("id")) {
		return nil, errZTEPath
	}
	key := sha256.Sum256([]byte(get("id") + ":" + get("size") + ":" + p))
	tmp := path.Join(path.Dir(p), ztePart+"upload-"+hex.EncodeToString(key[:16]))
	if action == "cancel" {
		return object{"ok": true}, root.Remove(tmp)
	}
	if _, err := root.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			err = fs.ErrExist
		}
		return nil, err
	}
	if action == "resume" {
		f, err := zteOpen(root, tmp, os.O_RDONLY)
		if errors.Is(err, fs.ErrNotExist) {
			return object{"offset": 0}, nil
		}
		if err != nil {
			return nil, err
		}
		defer f.Close()
		h := crc32.NewIEEE()
		n, err := io.Copy(h, f)
		if err == nil && n == 0 {
			err = root.Remove(tmp)
		}
		return object{"offset": n, "crc": h.Sum32()}, err
	}
	offset, err := strconv.ParseInt(get("offset"), 10, 64)
	b, decodeErr := base64.StdEncoding.DecodeString(get("data"))
	if err != nil || offset < 0 || offset > size || decodeErr != nil || int64(len(b)) > size-offset || (len(b) == 0 && offset != size) {
		return nil, errZTEPath
	}
	if err = m.checkWrite(root, size, offset); err != nil {
		return nil, err
	}
	flags := os.O_APPEND | os.O_WRONLY
	if offset == 0 {
		flags |= os.O_CREATE | os.O_EXCL
	}
	f, err := zteOpen(root, tmp, flags)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() != offset {
		return nil, errZTEChanged
	}
	if _, err = f.Write(b); err != nil {
		return nil, err
	}
	offset += int64(len(b))
	if offset == size {
		if err = f.Sync(); err != nil {
			return nil, err
		}
		if err = zteMove(root, tmp, p); err != nil {
			return nil, err
		}
	}
	return object{"offset": offset}, nil
}
