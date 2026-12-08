//go:build !windows

package version

import (
	"errors"
	"os"
	"syscall"
)

func replaceUpdateFile(from, to string) error { return os.Rename(from, to) }

func updateFileLocked(err error) bool {
	return errors.Is(err, syscall.EBUSY) || errors.Is(err, syscall.ETXTBSY)
}
