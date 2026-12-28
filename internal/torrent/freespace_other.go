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

// inode can't be told here, so a file with another date is taken for another file.
func inode(os.FileInfo) uint64 { return 0 }

// linkedElsewhere can't tell here, so a saved file stays.
func linkedElsewhere(os.FileInfo) bool { return false }
