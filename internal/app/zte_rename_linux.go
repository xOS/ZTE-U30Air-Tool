package app

import "golang.org/x/sys/unix"

func zteRenameExclusive(a int, src string, b int, dst string) error {
	err := unix.Renameat2(a, src, b, dst, unix.RENAME_NOREPLACE)
	if err != unix.EINVAL && err != unix.ENOSYS && err != unix.EOPNOTSUPP {
		return err
	}

	// Android's emulated DCIM (FUSE) rejects RENAME_NOREPLACE. Reserve the
	// destination exclusively before ordinary rename. Never remove a nonempty
	// directory or a replacement file when rolling back a failed reservation.
	var info, reserved, current unix.Stat_t
	if err = unix.Fstatat(a, src, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	flags := 0
	switch info.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		flags = unix.AT_REMOVEDIR
		if err = unix.Mkdirat(b, dst, 0700); err != nil {
			return err
		}
	case unix.S_IFREG:
		fd, err := unix.Openat(b, dst, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		if err = unix.Fstat(fd, &reserved); err != nil {
			return err
		}
	default:
		return errZTEPath
	}
	if err = unix.Fstatat(b, dst, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if flags == 0 && (reserved.Ino != current.Ino || current.Size != 0) {
		return errZTEChanged
	}
	err = unix.Renameat(a, src, b, dst)
	if err != nil && unix.Fstatat(b, dst, &reserved, unix.AT_SYMLINK_NOFOLLOW) == nil && reserved.Ino == current.Ino && (flags != 0 || reserved.Size == 0) {
		_ = unix.Unlinkat(b, dst, flags)
	}
	return err
}
