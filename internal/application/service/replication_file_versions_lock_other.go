//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd

package service

import (
	"errors"
	"os"
)

func lockVersionDirectory(*os.File) error {
	return errors.ErrUnsupported
}
