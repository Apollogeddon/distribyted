package fuse

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/stretchr/testify/require"
	"github.com/winfsp/cgofuse/fuse"
)

type mockFile struct {
	fs.BaseFile
	isDir bool
	size  int64
	data  []byte
}

func (m *mockFile) IsDir() bool  { return m.isDir }
func (m *mockFile) Size() int64  { return m.size }
func (m *mockFile) Close() error { return nil }
func (m *mockFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(m.data)) {
		return 0, nil
	}
	n := copy(p, m.data[off:])
	return n, nil
}
func (m *mockFile) Read(p []byte) (int, error) { return 0, nil }
func (m *mockFile) MatchHash(h string) bool    { return false }

type mockFilesystem struct {
	fs.Filesystem
	files map[string]*mockFile
}

func (m *mockFilesystem) Open(path string) (fs.File, error) {
	if f, ok := m.files[path]; ok {
		return f, nil
	}
	return nil, os.ErrNotExist
}

func (m *mockFilesystem) ReadDir(path string) (map[string]fs.File, error) {
	out := make(map[string]fs.File)
	for p, f := range m.files {
		out[p] = f
	}
	return out, nil
}

func (m *mockFilesystem) Create(path string) error {
	m.files[path] = &mockFile{isDir: false, size: 0}
	return nil
}
func (m *mockFilesystem) Remove(path string) error     { return nil }
func (m *mockFilesystem) Mkdir(path string) error      { return nil }
func (m *mockFilesystem) Rmdir(path string) error      { return nil }
func (m *mockFilesystem) Link(old, new string) error   { return nil }
func (m *mockFilesystem) Rename(old, new string) error { return nil }

func TestFS_Unit(t *testing.T) {
	require := require.New(t)
	mfs := &mockFilesystem{
		files: map[string]*mockFile{
			"/test.txt": {isDir: false, size: 4, data: []byte("test")},
		},
	}
	mfs.files["/test.txt"].SetIno(123)

	f := NewFS(mfs).(*FS)

	t.Run("Statfs", func(t *testing.T) {
		stat := &fuse.Statfs_t{}
		errc := f.Statfs("/", stat)
		require.Equal(0, errc)
		require.NotZero(stat.Bsize)
	})

	t.Run("Getattr Root", func(t *testing.T) {
		stat := &fuse.Stat_t{}
		errc := f.Getattr("/", stat, fhNone)
		require.Equal(0, errc)
		require.Equal(uint32(fuse.S_IFDIR|0o777), stat.Mode)
	})

	t.Run("Getattr File", func(t *testing.T) {
		stat := &fuse.Stat_t{}
		errc := f.Getattr("/test.txt", stat, fhNone)
		require.Equal(0, errc)
		require.Equal(uint32(fuse.S_IFREG|0o777), stat.Mode)
		require.Equal(int64(4), stat.Size)
		require.Equal(uint64(123), stat.Ino)
	})

	t.Run("Open and Read", func(t *testing.T) {
		errc, fh := f.Open("/test.txt", 0)
		require.Equal(0, errc)
		require.NotEqual(fhNone, fh)

		dest := make([]byte, 4)
		n := f.Read("/test.txt", dest, 0, fh)
		require.Equal(4, n)
		require.Equal([]byte("test"), dest)

		errc = f.Release("/test.txt", fh)
		require.Equal(0, errc)
	})

	t.Run("Short read before the end is an error", func(t *testing.T) {
		mfs.files["/short.bin"] = &mockFile{size: 8, data: []byte("half")}
		errc, fh := f.Open("/short.bin", 0)
		require.Equal(0, errc)
		require.Equal(-fuse.EIO, f.Read("/short.bin", make([]byte, 8), 0, fh))
		f.Release("/short.bin", fh)

		// the same bytes are fine where they are the end of the file
		mfs.files["/whole.bin"] = &mockFile{size: 4, data: []byte("half")}
		errc, fh = f.Open("/whole.bin", 0)
		require.Equal(0, errc)
		require.Equal(4, f.Read("/whole.bin", make([]byte, 8), 0, fh))
		f.Release("/whole.bin", fh)
	})

	t.Run("Readdir", func(t *testing.T) {
		var names []string
		fill := func(name string, stat *fuse.Stat_t, ofst int64) bool {
			names = append(names, name)
			return true
		}
		errc := f.Readdir("/", fill, 0, fhNone)
		require.Equal(0, errc)
		require.Contains(names, ".")
		require.Contains(names, "..")
		require.Contains(names, "/test.txt")
	})

	t.Run("Mutation Ops", func(t *testing.T) {
		require.Equal(0, f.Mkdir("/dir", 0o755))
		require.Equal(0, f.Rmdir("/dir"))
		require.Equal(0, f.Unlink("/test.txt"))
		require.Equal(0, f.Link("/test.txt", "/link.txt"))
		require.Equal(0, f.Rename("/test.txt", "/new.txt"))

		errc, fh := f.Create("/newfile", 0, 0o644)
		require.Equal(0, errc)
		f.Release("/newfile", fh)
	})

	t.Run("A video can't be copied here", func(t *testing.T) {
		require.Equal(4, f.Write("/test.txt", []byte("test"), 0, fhNone))
		require.Equal(-fuse.EFBIG, f.Write("/test.txt", []byte("data"), maxDropped-1, fhNone))
		require.Equal(-fuse.EFBIG, f.Truncate("/film.mkv", maxDropped+1, fhNone))
	})

	t.Run("Non-existent file", func(t *testing.T) {
		errc, _ := f.Open("/notexists", 0)
		require.Equal(-fuse.ENOENT, errc)
	})
}

// What a refused copy had made goes, and nothing else does.
func TestFS_RefusedCopyLeavesNothing(t *testing.T) {
	for name, copyTo := range map[string]func(f *FS, path string, fh uint64) int{
		"written":  func(f *FS, path string, fh uint64) int { return f.Write(path, make([]byte, 8), maxDropped, fh) },
		"made big": func(f *FS, path string, fh uint64) int { return f.Truncate(path, 1<<30, fh) },
	} {
		t.Run(name, func(t *testing.T) {
			mem := fs.NewMemory()
			require.NoError(t, mem.Storage.Add(fs.NewMemoryFile([]byte("a stream")), "/stream.mkv"))
			f := NewFS(mem).(*FS)
			errc, fh := f.Create("/film.mkv", 0, 0o644)
			require.Zero(t, errc)
			require.Equal(t, -fuse.EFBIG, copyTo(f, "/film.mkv", fh))
			require.Zero(t, f.Release("/film.mkv", fh))
			require.Equal(t, -fuse.ENOENT, f.Getattr("/film.mkv", &fuse.Stat_t{}, fhNone))

			require.Equal(t, -fuse.EFBIG, copyTo(f, "/stream.mkv", fhNone))
			require.Zero(t, f.Getattr("/stream.mkv", &fuse.Stat_t{}, fhNone))
		})
	}
}

func TestErrno(t *testing.T) {
	for err, want := range map[error]int{
		nil:                                      0,
		os.ErrNotExist:                           -fuse.ENOENT,
		os.ErrExist:                              -fuse.EEXIST,
		os.ErrPermission:                         -fuse.EPERM,
		fs.ErrNotEmpty:                           -fuse.ENOTEMPTY,
		fmt.Errorf("x: %w", fs.ErrEntryTooLarge): -fuse.EFBIG,
		fmt.Errorf("wrapped: %w", fs.ErrNotEmpty): -fuse.ENOTEMPTY,
		errors.New("anything else"):               -fuse.EIO,
	} {
		require.Equal(t, want, errno(err), "%v", err)
	}
}

// slowDirFs blocks ReadDir until release is closed, as listing an archive does while its
// central directory downloads.
type slowDirFs struct {
	fs.Filesystem
	listing, release chan struct{}
}

func (s *slowDirFs) ReadDir(p string) (map[string]fs.File, error) {
	close(s.listing)
	<-s.release
	return s.Filesystem.ReadDir(p)
}

// TestFileHandler_SlowListingDoesNotBlockReads guards against a slow listing stalling every
// open file: ListDir held the handle lock across ReadDir, a concurrent open queued for the
// write lock behind it, and every read then queued behind that.
func TestFileHandler_SlowListingDoesNotBlockReads(t *testing.T) {
	mem := fs.NewMemory()
	require.NoError(t, mem.Storage.Add(fs.NewMemoryFile([]byte("open already")), "/a.txt"))
	require.NoError(t, mem.Storage.Add(fs.NewMemoryFile([]byte("opened later")), "/b.txt"))
	slow := &slowDirFs{Filesystem: mem, listing: make(chan struct{}), release: make(chan struct{})}
	defer close(slow.release)
	fh := &fileHandler{fs: slow}

	open, err := fh.OpenHolder("/a.txt")
	require.NoError(t, err)

	go func() { _, _ = fh.ListDir("/") }()
	<-slow.listing

	done := make(chan error, 2)
	go func() {
		_, err := fh.OpenHolder("/b.txt")
		done <- err
		_, err = fh.GetFile("/a.txt", open)
		done <- err
	}()
	for _, what := range []string{"opening", "reading"} {
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal(what + " a file waited for an unrelated directory listing")
		}
	}
}

// Asking for the context of a call without a mount crashes on Windows.
func TestFS_GetattrOnlyAsksForTheCallerOnceMounted(t *testing.T) {
	f := NewFS(&mockFilesystem{files: map[string]*mockFile{"/test.txt": {size: 4}}}).(*FS)
	require.False(t, f.mounted.Load())
	stat := &fuse.Stat_t{Uid: 7, Gid: 7}
	require.Zero(t, f.Getattr("/test.txt", stat, fhNone))
	require.Zero(t, stat.Uid)
	require.Zero(t, stat.Gid)

	f.Init()
	require.True(t, f.mounted.Load())
}
