package fuse

import (
	"errors"
	"io"
	"math"
	"os"
	"sync"
	"sync/atomic"

	"github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/winfsp/cgofuse/fuse"

	dlog "github.com/Apollogeddon/distribyted/internal/log"
)

type FS struct {
	fuse.FileSystemBase
	fh *fileHandler

	log zerolog.Logger
	uid uint32
	gid uint32

	mounted atomic.Bool
}

func NewFS(fs fs.Filesystem) fuse.FileSystemInterface {
	l := dlog.Logger("fuse")
	return &FS{
		fh:  &fileHandler{fs: fs},
		log: l,
	}
}

// Init is called once the filesystem is mounted.
func (fs *FS) Init() {
	fs.mounted.Store(true)
}

// Statfs reports a fixed 100TB, all free: real capacity is meaningless here
// (content is on-demand from the network, not locally allocated), and tools
// like Sonarr/Radarr need to see ample free space to import into this mount
// without false "disk full" warnings.
func (fs *FS) Statfs(path string, stat *fuse.Statfs_t) int {
	stat.Bsize = 4096
	stat.Frsize = 4096
	stat.Blocks = 100 * 1024 * 1024 * 1024 * 1024 / 4096 // 100TB
	stat.Bfree = 100 * 1024 * 1024 * 1024 * 1024 / 4096  // 100TB
	stat.Bavail = 100 * 1024 * 1024 * 1024 * 1024 / 4096 // 100TB
	return 0
}

func (fs *FS) Open(path string, flags int) (errc int, fh uint64) {
	fh, err := fs.fh.OpenHolder(path)
	if os.IsNotExist(err) {
		fs.log.Debug().Str(dlog.KeyPath, path).Msg("file does not exists")
		return -fuse.ENOENT, fhNone

	}
	if err != nil {
		fs.log.Error().Err(err).Str(dlog.KeyPath, path).Msg("error opening file")
		return -fuse.EIO, fhNone
	}

	fs.log.Debug().Str(dlog.KeyPath, path).Uint64("fh", fh).Msg("file opened")
	return 0, fh
}

func (fs *FS) Opendir(path string) (errc int, fh uint64) {
	return fs.Open(path, 0)
}

func (fs *FS) Getattr(path string, stat *fuse.Stat_t, fh uint64) (errc int) {
	stat.Mode = 0o777
	if path == "/" {
		stat.Mode |= fuse.S_IFDIR
		stat.Ino = 1
		stat.Nlink = 2
		return 0
	}

	file, err := fs.fh.GetFile(path, fh)
	if os.IsNotExist(err) {
		fs.log.Debug().Str(dlog.KeyPath, path).Msg("file does not exists")
		return -fuse.ENOENT

	}
	if err != nil {
		fs.log.Error().Err(err).Str(dlog.KeyPath, path).Msg("error getting holder when reading file attributes")
		return -fuse.EIO
	}

	if file.IsDir() {
		stat.Mode |= fuse.S_IFDIR
	} else {
		stat.Mode |= fuse.S_IFREG
		stat.Size = file.Size()
		// Blocks intentionally left at 0, not derived from Size: this file's
		// data lives in a shared, evictable cache (GlobalCacheSize), not a
		// stable per-file disk allocation, so du-style "blocks actually
		// used" doesn't have a meaningful, stable answer here. Reporting
		// the full size as consumed blocks (the previous behavior) made du
		// and disk-usage tools show entire torrents as occupying real disk
		// space regardless of how much had actually been downloaded.
	}

	stat.Ino = file.Ino()
	stat.Nlink = file.Nlink()
	if file.IsDir() && stat.Nlink < 2 {
		stat.Nlink = 2
	}
	stat.Blksize = 4096

	now := fuse.Now()
	stat.Atim = now
	stat.Mtim = now
	stat.Ctim = now
	stat.Birthtim = now

	uid, gid, _ := fs.getContext()
	stat.Uid = uid
	stat.Gid = gid

	return 0
}

func (fs *FS) getContext() (uint32, uint32, int) {
	if fs.uid != 0 || fs.gid != 0 {
		return fs.uid, fs.gid, 0
	}

	// Without a mount there is no context, and asking for one on Windows calls a function that isn't
	// loaded. Recovering from that can crash Go itself (golang/go#81238).
	if !fs.mounted.Load() {
		return 0, 0, 0
	}

	return fuse.Getcontext()
}

func (fs *FS) Create(path string, flags int, mode uint32) (errc int, fh uint64) {
	fs.log.Info().Str(dlog.KeyPath, path).Msg("creating file")
	err := fs.fh.fs.Create(path)
	if err != nil {
		fs.log.Error().Err(err).Str(dlog.KeyPath, path).Msg("error creating file")
		return -fuse.EIO, fhNone
	}

	return fs.Open(path, flags)
}

// maxDropped is how much of a file can be written to the mount, which doesn't keep it. Sonarr and Radarr
// write a few bytes to see that they can. A whole video has to fail, or whoever moves one here would
// delete the original after it.
const maxDropped = 1 << 20

func (fs *FS) Write(path string, buf []byte, off int64, fh uint64) int {
	if off+int64(len(buf)) > maxDropped {
		return fs.refuse(path)
	}
	return len(buf)
}

// refuse fails the copy of a file into the mount, and removes the empty one it had made: left there, it
// passes for the video, and a link that would be the video can't take its name.
func (fs *FS) refuse(path string) int {
	fs.log.Warn().Str(dlog.KeyPath, path).Msg("a file can't be copied or moved into the mount, only linked from within it")
	if f, err := fs.fh.lookupFile(path); err == nil && isMade(f) {
		if err := fs.fh.fs.Remove(path); err != nil {
			fs.log.Warn().Err(err).Str(dlog.KeyPath, path).Msg("removing a refused file")
		}
	}
	return -fuse.EFBIG
}

// isMade reports whether f was made in the mount, and so holds nothing, rather than being a torrent's.
func isMade(f fs.File) bool {
	m, ok := f.(*fs.MemoryFile)
	return ok && m.Size() == 0
}

// Truncate, Mknod's mode/dev, Chmod, Chown, Utimens, and Access below are all
// no-ops for the same reason as Write above: real POSIX write semantics
// aren't supported, but returning success (rather than an error) is needed
// for tools like Sonarr/Radarr that expect a writable filesystem.
func (fs *FS) Truncate(path string, size int64, fh uint64) int {
	if size > maxDropped {
		return fs.refuse(path)
	}
	return 0
}

func (fs *FS) Mknod(path string, mode uint32, dev uint64) int {
	err := fs.fh.fs.Create(path)
	if err != nil {
		return -fuse.EIO
	}
	return 0
}

func (fs *FS) Chmod(path string, mode uint32) int {
	return 0
}

func (fs *FS) Chown(path string, uid uint32, gid uint32) int {
	return 0
}

func (fs *FS) Utimens(path string, tmsp []fuse.Timespec) int {
	return 0
}

func (fs *FS) Unlink(path string) int {
	fs.log.Info().Str(dlog.KeyPath, path).Msg("unlinking file")
	err := fs.fh.fs.Remove(path)
	if code := errno(err); code != -fuse.EIO {
		return code
	}
	if err != nil {
		fs.log.Error().Err(err).Str(dlog.KeyPath, path).Msg("error unlinking file")
		return -fuse.EIO
	}
	return 0
}

func (fs *FS) Access(path string, mask uint32) int {
	return 0
}

func (fs *FS) Read(path string, dest []byte, off int64, fh uint64) int {
	file, err := fs.fh.GetFile(path, fh)
	if os.IsNotExist(err) {
		fs.log.Error().Err(err).Str(dlog.KeyPath, path).Msg("file not found on READ operation")
		return -fuse.ENOENT

	}
	if err != nil {
		fs.log.Error().Err(err).Str(dlog.KeyPath, path).Msg("error getting holder reading data from file")
		return -fuse.EIO
	}

	// Clamp to whatever's left in the file, not just the buffer size, so a
	// read starting past EOF (off >= Size) returns 0 bytes instead of
	// reading garbage/out-of-range data.
	end := int(math.Min(float64(len(dest)), float64(file.Size()-off)))
	if end < 0 {
		end = 0
	}

	buf := dest[:end]

	n, err := file.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		log.Error().Err(err).Str(dlog.KeyPath, path).Msg("error reading data")
		return errno(err)
	}
	// buf ends at the file's size, so less is data missing, not the end. The kernel takes a short
	// read for the end of the file, zero-filling the rest and shrinking the size it caches.
	if n < len(buf) {
		log.Error().Str(dlog.KeyPath, path).Int64("off", off).Int("want", len(buf)).Int("got", n).
			Msg("read came up short before the end of the file")
		return -fuse.EIO
	}

	return n
}

func (fs *FS) Release(path string, fh uint64) int {
	fs.log.Debug().Str(dlog.KeyPath, path).Uint64("fh", fh).Msg("file released")
	if err := fs.fh.Remove(fh); err != nil {
		fs.log.Error().Err(err).Str(dlog.KeyPath, path).Msg("error getting holder when releasing file")
		return -fuse.EIO
	}

	return 0
}

func (fs *FS) Releasedir(path string, fh uint64) int {
	return fs.Release(path, fh)
}

func (fs *FS) Link(oldpath string, newpath string) int {
	fs.log.Info().Str("old", oldpath).Str("new", newpath).Msg("linking file")
	err := fs.fh.fs.Link(oldpath, newpath)
	if code := errno(err); code != -fuse.EIO {
		return code
	}
	if err != nil {
		fs.log.Error().Err(err).Str("oldpath", oldpath).Str("newpath", newpath).Msg("error linking file")
		return -fuse.EIO
	}

	return 0
}

func (fs *FS) Rename(oldpath string, newpath string) int {
	fs.log.Info().Str("old", oldpath).Str("new", newpath).Msg("renaming file")
	err := fs.fh.fs.Rename(oldpath, newpath)
	if code := errno(err); code != -fuse.EIO {
		return code
	}
	if err != nil {
		fs.log.Error().Err(err).Str("oldpath", oldpath).Str("newpath", newpath).Msg("error renaming file")
		return -fuse.EIO
	}

	return 0
}

func (fs *FS) Mkdir(path string, mode uint32) int {
	fs.log.Info().Str(dlog.KeyPath, path).Msg("mkdir operation")
	err := fs.fh.fs.Mkdir(path)
	if code := errno(err); code != -fuse.EIO {
		return code
	}
	if err != nil {
		fs.log.Error().Err(err).Str(dlog.KeyPath, path).Msg("error creating directory")
		return -fuse.EIO
	}

	return 0
}

func (fs *FS) Rmdir(path string) int {
	err := fs.fh.fs.Rmdir(path)
	if code := errno(err); code != -fuse.EIO {
		return code
	}
	if err != nil {
		fs.log.Error().Err(err).Str(dlog.KeyPath, path).Msg("error removing directory")
		return -fuse.EIO
	}

	return 0
}

func (fs *FS) Readdir(path string,
	fill func(name string, stat *fuse.Stat_t, ofst int64) bool,
	ofst int64,
	fh uint64,
) (errc int) {
	fill(".", nil, 0)
	fill("..", nil, 0)

	// listed afresh on each call: Opendir's handle is the folder itself, which keeps no listing
	paths, err := fs.fh.ListDir(path)
	if err != nil {
		fs.log.Error().Err(err).Str(dlog.KeyPath, path).Msg("error reading directory")
		return errno(err)
	}

	for _, p := range paths {
		if !fill(p, nil, 0) {
			fs.log.Error().Str(dlog.KeyPath, path).Msg("error adding directory")
			break
		}
	}

	return 0
}

// fhNone is the sentinel for "no file handle" — max uint64, since 0 and
// negative values are valid/unavailable respectively for this unsigned type.
const fhNone = ^uint64(0)

var (
	ErrHolderEmpty    = errors.New("file holder is empty")
	ErrBadHolderIndex = errors.New("holder index too big")
)

// fileHandler tracks open files by handle. mu guards opened and nothing else: listing a
// folder or opening a file can wait on the network for as long as the read timeout, and
// holding mu across that blocked every read of every open file behind any waiting Lock.
type fileHandler struct {
	mu     sync.RWMutex
	opened []fs.File
	fs     fs.Filesystem
}

func (fh *fileHandler) GetFile(path string, fhi uint64) (fs.File, error) {
	if fhi == fhNone {
		return fh.lookupFile(path)
	}

	fh.mu.RLock()
	defer fh.mu.RUnlock()
	return fh.get(fhi)
}

func (fh *fileHandler) ListDir(path string) ([]string, error) {
	var out []string
	files, err := fh.fs.ReadDir(path)
	if err != nil {
		return nil, err
	}
	for p := range files {
		out = append(out, p)
	}

	return out, nil
}

func (fh *fileHandler) OpenHolder(path string) (uint64, error) {
	file, err := fh.lookupFile(path)
	if err != nil {
		return fhNone, err
	}

	fh.mu.Lock()
	defer fh.mu.Unlock()

	for i, old := range fh.opened {
		if old == nil {
			fh.opened[i] = file
			return uint64(i), nil
		}
	}
	fh.opened = append(fh.opened, file)

	return uint64(len(fh.opened) - 1), nil
}

func (fh *fileHandler) get(fhi uint64) (fs.File, error) {
	if int(fhi) >= len(fh.opened) {
		return nil, ErrBadHolderIndex
	}
	h := fh.opened[int(fhi)]
	if h == nil {
		return nil, ErrHolderEmpty
	}

	return h, nil
}

func (fh *fileHandler) Remove(fhi uint64) error {
	fh.mu.Lock()
	defer fh.mu.Unlock()

	if fhi == fhNone {
		return nil
	}

	if int(fhi) >= len(fh.opened) {
		return ErrBadHolderIndex
	}
	f := fh.opened[int(fhi)]
	if f == nil {
		return ErrHolderEmpty
	}

	// the kernel has released the handle whatever Close says, so the slot is freed first
	fh.opened[int(fhi)] = nil

	return f.Close()
}

func (fh *fileHandler) lookupFile(path string) (fs.File, error) {
	file, err := fh.fs.Open(path)
	if err != nil {
		return nil, err
	}

	if file != nil {
		return file, nil
	}

	return nil, os.ErrNotExist
}

// errno maps a filesystem error to the FUSE error the kernel reports, -fuse.EIO for any
// error without a better one, and 0 for nil.
func errno(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, os.ErrNotExist):
		return -fuse.ENOENT
	case errors.Is(err, os.ErrExist):
		return -fuse.EEXIST
	case errors.Is(err, os.ErrPermission):
		return -fuse.EPERM
	case errors.Is(err, fs.ErrNotEmpty):
		return -fuse.ENOTEMPTY
	case errors.Is(err, fs.ErrEntryTooLarge):
		return -fuse.EFBIG
	default:
		return -fuse.EIO
	}
}
