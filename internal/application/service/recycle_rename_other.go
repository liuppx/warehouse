//go:build !linux && !darwin

package service

import "os"

func renameRecycleItemNoReplace(source, target string) error {
	if _, err := os.Lstat(target); err == nil {
		return os.ErrExist
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.Rename(source, target)
}
