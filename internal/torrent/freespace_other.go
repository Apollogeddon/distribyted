//go:build !linux && !darwin && !windows

package torrent

import (
	"errors"
	"syscall"
)

// freeSpace can't tell here, so a full disk is found out by a write that fails.
func freeSpace(string) (int64, bool) { return 0, false }

func isDiskFull(err error) bool { return errors.Is(err, syscall.ENOSPC) }
