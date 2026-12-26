//go:build linux

package service

import (
	"os"

	"golang.org/x/sys/unix"
)

func renameRecycleItemNoReplace(source, target string) error {
	err := unix.Renameat2(unix.AT_FDCWD, source, unix.AT_FDCWD, target, unix.RENAME_NOREPLACE)
	if err == unix.EEXIST {
		return os.ErrExist
	}
	return err
}
