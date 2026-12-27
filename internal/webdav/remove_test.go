package webdav

import (
	"errors"
	"os"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/fs"
)

var errDisk = errors.New("disk")

// failingFs fails to remove the paths in fail, and to list or open anything when broken.
type failingFs struct {
	*fs.Memory
	fail   map[string]error
	listed error
	opened error
}

func (f *failingFs) Remove(p string) error {
	if err := f.fail[p]; err != nil {
		return err
	}
	return f.Memory.Remove(p)
}

func (f *failingFs) Rmdir(p string) error {
	if err := f.fail[p]; err != nil {
		return err
	}
	return f.Memory.Rmdir(p)
}

func (f *failingFs) ReadDir(p string) (map[string]fs.File, error) {
	if f.listed != nil {
		return nil, f.listed
	}
	return f.Memory.ReadDir(p)
}

func (f *failingFs) Open(p string) (fs.File, error) {
	if f.opened != nil {
		return nil, f.opened
	}
	return f.Memory.Open(p)
}

// Deleting a folder that holds something that can't go reports it and keeps the folder, and
// a folder that can't be listed isn't taken for an empty one.
func TestRemoveAll_Failures(t *testing.T) {
	setup := func() (*failingFs, *WebDAV) {
		f := &failingFs{Memory: fs.NewMemory(), fail: map[string]error{}}
		require.NoError(t, f.Create("/films/2024/a.mkv"))
		require.NoError(t, f.Create("/other/b.mkv"))
		return f, newFS(f, zerolog.Nop())
	}
	kept := func(f *failingFs, p string) {
		f.listed, f.opened = nil, nil
		_, err := f.Open(p)
		require.NoError(t, err)
	}

	f, wd := setup()
	f.fail["/films/2024/a.mkv"] = os.ErrPermission
	require.ErrorIs(t, wd.RemoveAll(t.Context(), "films"), os.ErrPermission)
	kept(f, "/films/2024/a.mkv")

	f, wd = setup()
	f.listed = errDisk
	require.ErrorIs(t, wd.RemoveAll(t.Context(), "films"), errDisk)
	kept(f, "/films/2024/a.mkv")

	f, wd = setup()
	f.opened = errDisk
	require.ErrorIs(t, wd.RemoveAll(t.Context(), "films"), errDisk)
	kept(f, "/films/2024/a.mkv")

	f, wd = setup()
	require.NoError(t, f.Mkdir("/empty"))
	f.fail["/empty"] = errDisk
	require.ErrorIs(t, wd.RemoveAll(t.Context(), "empty"), errDisk)

	require.NoError(t, wd.RemoveAll(t.Context(), "films"))
	_, err := f.Open("/films")
	require.ErrorIs(t, err, os.ErrNotExist)
	kept(f, "/other/b.mkv")
	require.NoError(t, wd.RemoveAll(t.Context(), "films"), "gone already")
}
