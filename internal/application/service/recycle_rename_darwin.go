//go:build darwin

package service

import (
	"os"

	"golang.org/x/sys/unix"
)

func renameRecycleItemNoReplace(source, target string) error {
	err := unix.RenamexNp(source, target, unix.RENAME_EXCL)
	if err == unix.EEXIST {
		return os.ErrExist
	}
	return err
}
