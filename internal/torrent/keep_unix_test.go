//go:build linux || darwin

package torrent

import (
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The disk can be full before free space says so, as when a quota is used up.
func TestKeeper_GoesOnAfterAWriteFoundTheDiskFull(t *testing.T) {
	for _, full := range []error{syscall.ENOSPC, syscall.EDQUOT} {
		s := NewService(nil, &MockLoaderAdder{}, NewStats(), nil, 1, 1, false, false, NewTimings())
		t.Cleanup(s.cancel)
		k := &keeper{s: s, free: func(string) (int64, bool) { return 1 << 40, true }, jobs: map[string]*keepJob{}, wake: make(chan struct{}, 1)}
		j := &keepJob{hash: "a", cur: k.newCopy("a", t.TempDir())}
		k.jobs["a"], k.order = j, []string{"a"}
		k.fail(j, fmt.Errorf("writing piece 1: %w", full))
		require.Equal(t, "The disk is full", j.kept().Problem)

		k.afterRoom()
		require.Equal(t, KeepFailed, j.kept().State, "it isn't tried over and over")
		j.roomFrom = time.Now().Add(-time.Second)
		k.afterRoom()
		require.Equal(t, KeepSaving, j.kept().State)
	}
}
