package app

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// Use the opened volume and blocks available to ordinary users. In particular,
// space reserved by the filesystem for root must not count as upload capacity.
type zteSpace struct {
	total, free, block, reserve int64
	fat                         bool
}

func (m *zteFiles) capacity(root *os.Root) (zteSpace, error) {
	if m.measure != nil {
		return m.measure(root)
	}
	f, err := root.Open(".")
	if err != nil {
		return zteSpace{}, err
	}
	defer f.Close()
	var stat syscall.Statfs_t
	if err = syscall.Fstatfs(int(f.Fd()), &stat); err != nil {
		return zteSpace{}, err
	}
	block := int64(stat.Bsize)
	if block <= 0 || stat.Blocks == 0 || uint64(stat.Blocks) > math.MaxInt64/uint64(block) || stat.Bavail > stat.Blocks {
		return zteSpace{}, errors.New("无法核实剩余空间，已停止写入")
	}
	space := zteSpace{total: int64(stat.Blocks) * block, free: int64(stat.Bavail) * block, block: block, reserve: 512 << 20, fat: stat.Type == 0x4d44}
	if strings.HasPrefix(strings.TrimPrefix(root.Name(), "/"), "mnt/media_rw/") {
		space.reserve = min(space.total/100, 64<<20)
	}
	return space, nil
}
func (s zteSpace) usable() int64 { return max(0, s.free-s.reserve) }
func (s zteSpace) describe() object {
	return object{"total": s.total, "free": s.free, "usable": s.usable(), "reserve": s.reserve}
}

type zteSpaceError struct{ need, usable, reserve int64 }

func (e *zteSpaceError) Error() string {
	return fmt.Sprintf("空间不足，预计还需写入 %s，可写 %s，尚缺 %s（保留 %s）", zteBytes(e.need), zteBytes(e.usable), zteBytes(e.need-e.usable), zteBytes(e.reserve))
}
func zteBytes(n int64) string {
	for _, unit := range []struct {
		size int64
		name string
	}{{1 << 40, "TiB"}, {1 << 30, "GiB"}, {1 << 20, "MiB"}, {1 << 10, "KiB"}} {
		if n >= unit.size {
			return fmt.Sprintf("%.2f %s", float64(n)/float64(unit.size), unit.name)
		}
	}
	return fmt.Sprintf("%d B", n)
}

// Round each remaining payload separately and allow a block for metadata.
// Keep the arithmetic bounded even for untrusted JSON sizes and offsets.
func (s zteSpace) add(need, size, offset int64) (int64, error) {
	if size < 0 || offset < 0 || offset > size || size > 1<<53-1 {
		return 0, errors.New("无效的文件大小或续传位置")
	}
	if s.fat && size > math.MaxUint32 {
		return 0, errors.New("FAT32 单文件必须小于 4 GiB，请更换存储卷")
	}
	part := ((size-offset+s.block-1)/s.block + 1) * s.block
	if need > math.MaxInt64-part {
		return 0, errors.New("所选文件总大小超出限制")
	}
	return need + part, nil
}
func (s zteSpace) check(need int64) error {
	if need > s.usable() {
		return &zteSpaceError{need, s.usable(), s.reserve}
	}
	return nil
}
func (m *zteFiles) checkWrite(root *os.Root, size, offset int64) error {
	space, err := m.capacity(root)
	if err != nil {
		return err
	}
	need, err := space.add(0, size, offset)
	if err != nil {
		return err
	}
	return space.check(need)
}

func (m *zteFiles) plan(root *os.Root, in object) (object, error) {
	space, err := m.capacity(root)
	if err != nil {
		return nil, err
	}
	files, ok := in["files"].([]any)
	if !ok || len(files) == 0 || len(files) > 10000 {
		return nil, errZTELimit
	}
	var need int64
	for _, entry := range files {
		file, _ := entry.(object)
		parse := func(key string) (int64, error) {
			value, _ := file[key].(string)
			return strconv.ParseInt(value, 10, 64)
		}
		size, a := parse("size")
		offset, b := parse("offset")
		if a != nil || b != nil {
			return nil, errors.New("无法核算文件大小")
		}
		need, err = space.add(need, size, offset)
		if err != nil {
			return nil, err
		}
	}
	result := space.describe()
	result["need"] = need
	return result, space.check(need)
}
