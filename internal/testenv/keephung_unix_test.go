//go:build linux || darwin

package testenv

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// hang has a file's disk no longer answer, which a pipe that nobody writes to does as well.
func hang(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, os.Remove(name))
	require.NoError(t, syscall.Mkfifo(name, 0o600))
	t.Cleanup(func() {
		if w, err := os.OpenFile(name, os.O_RDWR, 0); err == nil {
			time.Sleep(100 * time.Millisecond)
			_ = w.Close()
		}
	})
}

func TestKeep_StreamsOnWhenTheDiskHangs(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	hash, film := e.film(keepRoute, "Film", 401, 2<<20)
	e.setLocation(hash, e.folder)
	e.waitState(hash, "uploading")
	hang(t, filepath.Join(e.folder, "Film", "film.mkv"))

	start := time.Now()
	e.requireStreams("Film/film.mkv", film) // from peers
	require.Less(t, time.Since(start), 25*time.Second, "it waits for the disk once, and for less than a read may take")

	// nor does looking at it hold up the others at a start
	e.stop()
	e.start()
	other, film := e.film(saveRoute, "Other", 402, 1<<20)
	e.waitState(other, "pausedUP")
	e.requireFile("done/Other/film.mkv", film)
}
