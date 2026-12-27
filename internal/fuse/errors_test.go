package fuse

import (
	"errors"
	"io"
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/winfsp/cgofuse/fuse"

	"github.com/Apollogeddon/distribyted/internal/fs"
)

var errDisk = errors.New("disk")

// brokenFs answers everything with err.
type brokenFs struct{ err error }

func (b brokenFs) Open(string) (fs.File, error)               { return nil, b.err }
func (b brokenFs) ReadDir(string) (map[string]fs.File, error) { return nil, b.err }
func (b brokenFs) Link(string, string) error                  { return b.err }
func (b brokenFs) Rename(string, string) error                { return b.err }
func (b brokenFs) Mkdir(string) error                         { return b.err }
func (b brokenFs) Rmdir(string) error                         { return b.err }
func (b brokenFs) Create(string) error                        { return b.err }
func (b brokenFs) Remove(string) error                        { return b.err }

// What the filesystem refuses, the kernel hears as the matching error, so a program is told
// that a folder isn't empty or that it can't delete a torrent's file, not that the disk broke.
func TestFS_ErrorsReachTheKernel(t *testing.T) {
	for _, c := range []struct {
		err  error
		want int
	}{
		{os.ErrNotExist, -fuse.ENOENT},
		{os.ErrPermission, -fuse.EPERM},
		{os.ErrExist, -fuse.EEXIST},
		{fs.ErrNotEmpty, -fuse.ENOTEMPTY},
		{errDisk, -fuse.EIO},
	} {
		f := NewFS(brokenFs{c.err}).(*FS)
		require.Equal(t, c.want, f.Unlink("/a"), c.err)
		require.Equal(t, c.want, f.Rmdir("/a"), c.err)
		require.Equal(t, c.want, f.Mkdir("/a", 0o777), c.err)
		require.Equal(t, c.want, f.Link("/a", "/b"), c.err)
		require.Equal(t, c.want, f.Rename("/a", "/b"), c.err)
		none := func(string, *fuse.Stat_t, int64) bool { return true }
		require.Equal(t, c.want, f.Readdir("/", none, 0, fhNone), c.err)

		opening := -fuse.EIO
		if errors.Is(c.err, os.ErrNotExist) {
			opening = -fuse.ENOENT
		}
		code, fh := f.Opendir("/a")
		require.Equal(t, opening, code, c.err)
		require.Equal(t, fhNone, fh)
		require.Equal(t, opening, f.Getattr("/a", &fuse.Stat_t{}, fhNone), c.err)
		require.Equal(t, opening, f.Read("/a", make([]byte, 1), 0, fhNone), c.err)
		require.Equal(t, -fuse.EIO, f.Mknod("/a", 0, 0))
		code, fh = f.Create("/a", 0, 0)
		require.Equal(t, -fuse.EIO, code)
		require.Equal(t, fhNone, fh)
	}
}

type readErrFile struct {
	mockFile
	n        int
	err      error
	closeErr error
}

func (r *readErrFile) ReadAt([]byte, int64) (int, error) { return r.n, r.err }
func (r *readErrFile) Close() error                      { return r.closeErr }

// A read that got less than there is fails: the kernel would take it for the file's end and
// give the player zeros.
func TestFS_ReadThatComesUpShortFails(t *testing.T) {
	mem := fs.NewMemory()
	require.NoError(t, mem.Storage.Add(&readErrFile{mockFile: mockFile{size: 100}, n: 3, err: io.EOF}, "/short"))
	require.NoError(t, mem.Storage.Add(&readErrFile{mockFile: mockFile{size: 100}, err: fs.ErrReadTimeout}, "/stalled"))
	require.NoError(t, mem.Storage.Add(&readErrFile{mockFile: mockFile{size: 100}, err: fs.ErrEntryTooLarge}, "/large"))
	require.NoError(t, mem.Storage.Add(fs.NewMemoryFile([]byte("hello")), "/ok"))
	f := NewFS(mem).(*FS)
	b := make([]byte, 10)
	require.Equal(t, -fuse.EIO, f.Read("/short", b, 0, fhNone))
	require.Equal(t, -fuse.EIO, f.Read("/stalled", b, 0, fhNone))
	require.Equal(t, -fuse.EFBIG, f.Read("/large", b, 0, fhNone))
	require.Equal(t, 2, f.Read("/ok", b, 3, fhNone), "up to the end")
	require.Zero(t, f.Read("/ok", b, 5, fhNone))
	require.Zero(t, f.Read("/ok", b, 500, fhNone))
}

func TestFS_Handles(t *testing.T) {
	mem := fs.NewMemory()
	require.NoError(t, mem.Storage.Add(&readErrFile{closeErr: errDisk}, "/broken"))
	require.NoError(t, mem.Storage.Add(fs.NewMemoryFile([]byte("hello")), "/ok"))
	f := NewFS(mem).(*FS)

	_, first := f.Open("/broken", 0)
	_, second := f.Open("/ok", 0)
	require.NotEqual(t, first, second)
	require.Equal(t, -fuse.EIO, f.Release("/broken", first))
	_, err := f.fh.GetFile("/broken", first)
	require.ErrorIs(t, err, ErrHolderEmpty)
	require.Equal(t, -fuse.EIO, f.Releasedir("/broken", first), "released already")
	require.Equal(t, -fuse.EIO, f.Release("/ok", 99))
	_, err = f.fh.GetFile("/ok", 99)
	require.ErrorIs(t, err, ErrBadHolderIndex)
	require.Zero(t, f.Release("/ok", fhNone))

	_, reused := f.Open("/ok", 0)
	require.Equal(t, first, reused, "freed though its file failed to close")
	require.Equal(t, 5, f.Read("/ok", make([]byte, 10), 0, second), "the other handle is untouched")
}

// Apps that import into the mount set sizes, owners and times on what they make: that is
// accepted, and changes nothing.
func TestFS_WritesAreAcceptedAndIgnored(t *testing.T) {
	mem := fs.NewMemory()
	require.NoError(t, mem.Storage.Add(fs.NewMemoryFile([]byte("hello")), "/a"))
	f := NewFS(mem).(*FS)
	require.Equal(t, 3, f.Write("/a", []byte("bye"), 0, fhNone))
	require.Zero(t, f.Truncate("/a", 0, fhNone))
	require.Zero(t, f.Chmod("/a", 0o600))
	require.Zero(t, f.Chown("/a", 1, 1))
	require.Zero(t, f.Utimens("/a", nil))
	require.Zero(t, f.Access("/a", 0))
	b := make([]byte, 5)
	require.Equal(t, 5, f.Read("/a", b, 0, fhNone))
	require.Equal(t, "hello", string(b))
	require.Zero(t, f.Mknod("/new", 0, 0))
	require.Zero(t, f.Getattr("/new", &fuse.Stat_t{}, fhNone))
}

func TestFS_ReaddirStopsWhenTheBufferIsFull(t *testing.T) {
	mem := fs.NewMemory()
	for _, n := range []string{"/a", "/b", "/c"} {
		require.NoError(t, mem.Create(n))
	}
	n := 0
	fill := func(name string, _ *fuse.Stat_t, _ int64) bool {
		if name != "." && name != ".." {
			n++
		}
		return false
	}
	require.Zero(t, NewFS(mem).Readdir("/", fill, 0, fhNone))
	require.Equal(t, 1, n)
}

type nilFileFs struct{ brokenFs }

func TestFileHandler_NoFileIsNotFound(t *testing.T) {
	_, err := (&fileHandler{fs: nilFileFs{}}).OpenHolder("/a")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestHandler_MountPointThatCantBeMade(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a folder on a drive is left to WinFsp")
	}
	blocked := t.TempDir() + "/file"
	require.NoError(t, os.WriteFile(blocked, nil, 0o600))
	h := NewHandler(false, blocked+"/a/mount")
	m := &mockHost{}
	h.host = m
	require.Error(t, h.Mount(nil))
	require.False(t, m.wasMountCalled())
	require.False(t, h.Mounted())
}
