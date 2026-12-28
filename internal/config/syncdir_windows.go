//go:build windows

package config

import (
	"errors"
	"os"
	"syscall"
)

// Windows does not expose a portable directory fsync operation through os.File.
func syncDir(string) error {
	return nil
}

func isMountBusyOrCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EBUSY)
}

func isDirUnwritable(err error) bool {
	return errors.Is(err, syscall.EACCES) || os.IsPermission(err)
}
