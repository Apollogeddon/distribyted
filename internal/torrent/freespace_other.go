//go:build !linux && !darwin && !windows

package torrent

import (
	"errors"
	"os"
	"syscall"
)

// freeSpace can't tell here, so a full disk is found out by a write that fails.
func freeSpace(string) (int64, bool) { return 0, false }

func isDiskFull(err error) bool { return errors.Is(err, syscall.ENOSPC) }

// linkedElsewhere can't tell here, so a saved file stays.
func linkedElsewhere(os.FileInfo) bool { return false }
