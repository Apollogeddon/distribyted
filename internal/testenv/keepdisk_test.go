package testenv

import (
	"cmp"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// lossyDisk is a disk that fails to keep what was written, which the system says once, for those
// writes alone.
type lossyDisk struct {
	mu     sync.Mutex
	broken bool // from now on
	fail   error
}

func (d *lossyDisk) sync(f *os.File) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.broken {
		return f.Sync()
	}
	d.broken = false
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := os.Truncate(f.Name(), 0); err != nil {
		return err
	}
	return cmp.Or(os.Truncate(f.Name(), fi.Size()), d.fail)
}

func (d *lossyDisk) breaks(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.broken, d.fail = true, err
}

func TestKeep_StopsWhenWritesDontReachTheDisk(t *testing.T) {
	var disk lossyDisk
	e := newKeepEnv(t)
	e.sync = disk.sync
	e.start()
	film := randomContent(211, 4<<20)
	disk.breaks(os.ErrDeadlineExceeded)
	hash := e.add("Film", []PackFile{{Path: []string{"film.mkv"}, Content: film}})
	e.setLocation(hash, e.folder)
	i := e.waitState(hash, "error")
	require.Zero(t, i.Completed, "what was lost isn't there")
	require.NoFileExists(t, filepath.Join(e.folder, "Film", "film.mkv"))

	require.NoError(t, e.app.Service.RetryKeep(hash))
	for end := time.Now().Add(60 * time.Second); e.info(hash).State != "uploading"; time.Sleep(50 * time.Millisecond) {
		require.True(t, time.Now().Before(end), "%+v", e.info(hash))
		require.NotEqual(t, "error", e.info(hash).State)
	}
	e.requireFile("Film/film.mkv", film)
}
