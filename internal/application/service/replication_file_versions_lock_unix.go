//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package service

import (
	"os"
	"syscall"
)

func lockVersionDirectory(dir *os.File) error {
	return syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}
