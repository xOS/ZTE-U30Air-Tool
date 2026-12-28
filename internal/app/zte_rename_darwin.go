package app

import "golang.org/x/sys/unix"

func zteRenameExclusive(a int, src string, b int, dst string) error {
	return unix.RenameatxNp(a, src, b, dst, unix.RENAME_EXCL)
}
