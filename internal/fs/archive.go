package fs

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/Apollogeddon/distribyted/internal/iio"
	"github.com/bodgit/sevenzip"
	"github.com/nwaples/rardecode/v2"
)

var _ loader = &Zip{}

type Zip struct{}

func (fs *Zip) getFiles(reader iio.Reader, size int64) (map[string]*ArchiveFile, error) {
	zr, err := zip.NewReader(reader, size)
	if err != nil {
		return nil, err
	}

	out := make(map[string]*ArchiveFile)
	for _, f := range zr.File {
		f := f
		if f.FileInfo().IsDir() {
			continue
		}

		rf := func() (io.Reader, error) {
			return f.Open()
		}

		n := filepath.Join(string(os.PathSeparator), f.Name) //nolint:gosec // G305: a path in the virtual filesystem, never on disk; joining onto the root cleans away any ".."
		af := NewArchiveFile(rf, f.FileInfo().Size())
		// bit 0 is set on an encrypted entry
		if f.Method == zip.Store && f.Flags&1 == 0 && f.CompressedSize64 == f.UncompressedSize64 {
			af.direct = func() (iio.Reader, error) {
				off, err := f.DataOffset()
				if err != nil {
					return nil, err
				}
				return sectionReader{io.NewSectionReader(reader, off, af.len)}, nil
			}
		}

		out[n] = af
	}

	return out, nil
}

// sectionReader is an entry that's in its archive uncompressed, read where it lies.
type sectionReader struct{ *io.SectionReader }

func (sectionReader) Close() error { return nil }

var _ loader = &SevenZip{}

type SevenZip struct{}

func (fs *SevenZip) getFiles(reader iio.Reader, size int64) (map[string]*ArchiveFile, error) {
	r, err := sevenzip.NewReader(reader, size)
	if err != nil {
		return nil, err
	}

	out := make(map[string]*ArchiveFile)
	for _, f := range r.File {
		f := f
		if f.FileInfo().IsDir() {
			continue
		}

		rf := func() (io.Reader, error) {
			return f.Open()
		}

		af := NewArchiveFile(rf, f.FileInfo().Size())
		n := filepath.Join(string(os.PathSeparator), f.Name)

		out[n] = af
	}

	return out, nil
}

var _ loader = &Rar{}

// Rar reads a .rar, split over several files or not.
type Rar struct {
	// name is the archive's file name, which the names of its other parts follow from, and
	// beside the files they're looked for among. Without them it's an archive in one file.
	name   string
	beside *siblings
}

func (fs *Rar) parts() int { return fs.beside.len() }

func (fs *Rar) getFiles(reader iio.Reader, size int64) (map[string]*ArchiveFile, error) {
	name := fs.name
	if name == "" {
		name = "archive.rar"
	}
	vols := rardecode.FileSystem(volumes{name: name, r: reader, size: size, beside: fs.beside})
	fs.beside.askForEdges(name)
	// what's in a torrent is checked as it downloads, and an entry being checked can't be read
	// from its middle
	files, err := rardecode.List(name, vols, rardecode.SkipCheck)
	if err != nil {
		return nil, err
	}

	out := make(map[string]*ArchiveFile)
	for _, f := range files {
		if f.IsDir {
			continue
		}
		rf := func() (io.Reader, error) {
			r, err := f.Open()
			if errors.Is(err, rardecode.ErrSolidOpen) {
				return openSolidEntry(name, vols, f.Name)
			}
			return r, err
		}
		af := NewArchiveFile(rf, f.UnPackedSize)
		if !f.Solid && !f.UnKnownSize {
			open := func() (io.ReadSeekCloser, error) {
				r, err := f.Open()
				if err != nil {
					return nil, err
				}
				// only an entry that isn't compressed or encrypted can seek
				sr, ok := r.(io.ReadSeekCloser)
				if !ok {
					_ = r.Close()
					return nil, errNotDirect
				}
				return sr, nil
			}
			af.direct = func() (iio.Reader, error) {
				r, err := open()
				if err != nil {
					return nil, err
				}
				return &seekReader{open: open, size: af.len, idle: []*seekable{{ReadSeekCloser: r, left: af.len}}}, nil
			}
		}
		out[filepath.Join(string(os.PathSeparator), f.Name)] = af
	}

	return out, nil
}

// openSolidEntry reads a solid archive, whose entries build on those before them, from its
// start up to the entry.
func openSolidEntry(archive string, vols rardecode.Option, name string) (io.Reader, error) {
	r, err := rardecode.OpenReader(archive, vols)
	if err != nil {
		return nil, err
	}
	for {
		header, err := r.Next()
		if err != nil {
			_ = r.Close()
			if errors.Is(err, io.EOF) {
				return nil, os.ErrNotExist
			}
			return nil, err
		}
		if header.Name == name {
			return r, nil
		}
	}
}

// maxIdleSeekers is how many readers of an entry are kept for the next reads, one for each
// place it's being read.
const maxIdleSeekers = 3

// seekReader reads at offsets through an entry's readers, which seek. Reads at once in different
// places each have their own.
type seekReader struct {
	open func() (io.ReadSeekCloser, error)
	size int64

	mu     sync.Mutex
	idle   []*seekable // the one read last, last
	closed bool
	pos    int64 // where the next Read starts
}

type seekable struct {
	io.ReadSeekCloser
	// at is where it is, and left how much more it gives: it stops once it has read the entry's
	// size in all, wherever it seeked to between, so another is opened before that
	at, left int64
}

// take is the idle reader nearest off with n bytes left in it, or a new one if none is near and
// few are kept.
func (s *seekReader) take(off, n int64) (*seekable, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, os.ErrClosed
	}
	best, dist := -1, int64(math.MaxInt64)
	for i, r := range s.idle {
		if d := max(off-r.at, r.at-off); r.left >= n && d < dist {
			best, dist = i, d
		}
	}
	if best >= 0 && (dist <= seqSlack || len(s.idle) >= maxIdleSeekers) {
		r := s.idle[best]
		s.idle = slices.Delete(s.idle, best, best+1)
		s.mu.Unlock()
		return r, nil
	}
	s.mu.Unlock()
	r, err := s.open()
	if err != nil {
		return nil, err
	}
	return &seekable{ReadSeekCloser: r, left: s.size}, nil
}

func (s *seekReader) put(r *seekable) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || r.left == 0 {
		_ = r.Close()
		return
	}
	s.idle = append(s.idle, r)
	if len(s.idle) > maxIdleSeekers {
		_ = s.idle[0].Close()
		s.idle = slices.Delete(s.idle, 0, 1)
	}
}

func (s *seekReader) ReadAt(p []byte, off int64) (n int, err error) {
	defer recoverArchive(&err)
	if off >= s.size {
		return 0, io.EOF
	}
	want := p[:min(int64(len(p)), s.size-off)]
	r, err := s.take(off, int64(len(want)))
	if err != nil {
		return 0, err
	}
	good := false
	defer func() {
		// one that failed, or crashed, isn't read again
		if good {
			s.put(r)
		} else {
			_ = r.Close()
		}
	}()
	if off != r.at {
		if _, err := r.Seek(off, io.SeekStart); err != nil {
			return 0, err
		}
	}
	n, err = io.ReadFull(r, want)
	r.at, r.left = off+int64(n), r.left-int64(n)
	if err != nil {
		return n, err
	}
	good = true
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (s *seekReader) Read(p []byte) (int, error) {
	s.mu.Lock()
	pos := s.pos
	s.mu.Unlock()
	n, err := s.ReadAt(p, pos)
	s.mu.Lock()
	s.pos = pos + int64(n)
	s.mu.Unlock()
	if n > 0 && errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

func (s *seekReader) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, r := range s.idle {
		_ = r.Close()
	}
	s.idle = nil
	return nil
}

type loader interface {
	getFiles(r iio.Reader, size int64) (map[string]*ArchiveFile, error)
}

var _ Filesystem = &archive{}

type archive struct {
	r iio.Reader
	s *storage

	size    int64
	mu      sync.Mutex
	loaded  bool
	loadErr error
	parts   int // how many files its folder had when it was last listed
	l       loader
}

func NewArchive(r iio.Reader, size int64, l loader) *archive {
	return &archive{
		r:    r,
		s:    newStorage(GetSupportedFactories()),
		size: size,
		l:    l,
	}
}

// errArchivePanic is what a damaged or crafted archive that crashes its reader comes to. The
// readers run in the mount's goroutines, where a panic would end the whole process.
var errArchivePanic = errors.New("the archive can't be read")

func recoverArchive(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("%w: %v", errArchivePanic, r)
	}
}

func listArchive(l loader, r iio.Reader, size int64) (files map[string]*ArchiveFile, err error) {
	defer recoverArchive(&err)
	return l.getFiles(r, size)
}

// guardedReader is an entry's reader, with a panic made an error.
type guardedReader struct{ io.Reader }

func (g guardedReader) Read(p []byte) (n int, err error) {
	defer recoverArchive(&err)
	return g.Reader.Read(p)
}

// loadOnce reads the archive's listing the first time it's needed. A corrupt archive stays
// failed, but a read that timed out, on a slow or empty swarm, is tried again next time
// rather than leaving the archive broken until restart.
func (fs *archive) loadOnce() error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	// one that was missing a part is listed again once its folder has more files
	split, _ := fs.l.(interface{ parts() int })
	parts := 0
	if split != nil {
		parts = split.parts()
	}
	if fs.loaded && (fs.loadErr == nil || parts == fs.parts) {
		return fs.loadErr
	}
	fs.parts = parts

	files, err := listArchive(fs.l, fs.r, fs.size)
	if err != nil {
		if errors.Is(err, ErrReadTimeout) || errors.Is(err, errReaderAbandoned) {
			return err
		}
		fs.loaded, fs.loadErr = true, err
		return err
	}

	for name, file := range files {
		if err := fs.s.Add(file, name); err != nil {
			fs.loaded, fs.loadErr = true, err
			return err
		}
	}
	fs.loaded, fs.loadErr = true, nil
	return nil
}

// Close releases the reader the archive was opened with.
func (fs *archive) Close() error {
	if c, ok := fs.r.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func (fs *archive) Open(filename string) (File, error) {
	if filename == separator || filename == string(os.PathSeparator) {
		return &Dir{}, nil
	}

	if err := fs.loadOnce(); err != nil {
		return nil, err
	}

	f, err := fs.s.Get(filename)
	if err != nil {
		return nil, err
	}

	if af, ok := f.(*ArchiveFile); ok {
		return af.NewHandle(), nil
	}

	return f, nil
}

// Source returns the file a nested archive at filename was opened from.
func (fs *archive) Source(filename string) (File, bool) {
	if err := fs.loadOnce(); err != nil {
		return nil, false
	}
	return fs.s.Source(filename)
}

func (fs *archive) ReadDir(path string) (map[string]File, error) {
	if err := fs.loadOnce(); err != nil {
		return nil, err
	}

	return fs.s.Children(path)
}

func (fs *archive) Link(oldpath, newpath string) error {
	return os.ErrPermission
}

func (fs *archive) Rename(oldpath, newpath string) error {
	return os.ErrPermission
}

func (fs *archive) Mkdir(path string) error {
	return os.ErrPermission
}

func (fs *archive) Rmdir(path string) error {
	return os.ErrPermission
}

// Create and Remove refuse, like the other changes: an archive is read only, and removing
// an entry would only hide it until the archive is listed again.
func (fs *archive) Create(path string) error {
	return os.ErrPermission
}

func (fs *archive) Remove(path string) error {
	return os.ErrPermission
}

var _ File = &ArchiveFile{}

// ErrEntryTooLarge is reading an archive entry bigger than the extraction limit.
var ErrEntryTooLarge = errors.New("archive entry is larger than the extraction limit")

// extractLimit is the largest archive entry that is extracted to disk to be read; 0 means
// no limit. Archives are read by extracting each entry as it is read into a temporary file,
// so without a limit a crafted torrent could fill the disk.
var extractLimit atomic.Int64

// SetExtractLimit sets the largest archive entry, in bytes, that may be extracted. 0 means
// no limit.
func SetExtractLimit(n int64) { extractLimit.Store(max(n, 0)) }

func init() { SetExtractLimit(DefaultExtractLimit) }

// DefaultExtractLimit is the extraction limit when the configuration sets none.
const DefaultExtractLimit = 4 << 30

// errNotDirect is an entry that has to be extracted to be read.
var errNotDirect = errors.New("the entry has to be extracted")

func NewArchiveFile(open func() (io.Reader, error), len int64) *ArchiveFile {
	return &ArchiveFile{
		open: open,
		len:  len,
	}
}

// ArchiveFile is an entry in an archive. Its handles share one extracted copy, made when
// the first of them reads and removed when the last of them closes.
type ArchiveFile struct {
	BaseFile
	open func() (io.Reader, error)
	// direct, if set, reads the entry where it lies in the archive, so nothing is extracted. It
	// fails with errNotDirect for one that turns out to need it.
	direct func() (iio.Reader, error)
	len    int64

	// limit overrides the extraction limit for this entry; 0 uses SetExtractLimit's.
	limit int64

	mu     sync.Mutex
	shared iio.Reader
	users  int
}

func (d *ArchiveFile) openDirect() (r iio.Reader, err error) {
	defer recoverArchive(&err)
	return d.direct()
}

func (d *ArchiveFile) openGuarded() (r io.Reader, err error) {
	defer recoverArchive(&err)
	return d.open()
}

// acquire returns the entry's extracted copy, starting it if no handle has it open.
func (d *ArchiveFile) acquire() (iio.Reader, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.shared == nil && d.direct != nil {
		r, err := d.openDirect()
		if err != nil && !errors.Is(err, errNotDirect) {
			return nil, err
		}
		if err == nil {
			d.shared = r
		}
	}
	if d.shared == nil {
		limit := d.limit
		if limit == 0 {
			limit = extractLimit.Load()
		}
		if limit > 0 && d.len > limit {
			return nil, fmt.Errorf("%w (%d bytes, limit %d)", ErrEntryTooLarge, d.len, limit)
		}
		raw, err := d.openGuarded()
		if err != nil {
			return nil, err
		}
		// a header can claim one size and the data run on; nothing past the claimed size is
		// written to disk
		src := limitedReadCloser{Reader: io.LimitReader(guardedReader{raw}, d.len)}
		if c, ok := raw.(io.Closer); ok {
			src.Closer = c
		}
		r, err := iio.NewDiskTeeReader(src)
		if err != nil {
			_ = src.Close()
			return nil, err
		}
		d.shared = r
	}
	d.users++
	return d.shared, nil
}

func (d *ArchiveFile) release() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.users--
	if d.users > 0 || d.shared == nil {
		return nil
	}
	err := d.shared.Close()
	d.shared = nil
	return err
}

type limitedReadCloser struct {
	io.Reader
	io.Closer
}

func (l limitedReadCloser) Close() error {
	if l.Closer == nil {
		return nil
	}
	return l.Closer.Close()
}

func (d *ArchiveFile) NewHandle() *ArchiveFileHandle {
	return &ArchiveFileHandle{
		ArchiveFile: d,
	}
}

func (d *ArchiveFile) Size() int64 {
	return d.len
}

func (d *ArchiveFile) IsDir() bool {
	return false
}

func (d *ArchiveFile) Close() (err error) {
	return nil
}

func (d *ArchiveFile) Read(p []byte) (n int, err error) {
	return 0, io.EOF
}

func (d *ArchiveFile) ReadAt(p []byte, off int64) (n int, err error) {
	return 0, io.EOF
}

var _ File = &ArchiveFileHandle{}

// ArchiveFileHandle is one reader of an archive entry, with its own position in the
// entry's shared extracted copy.
type ArchiveFileHandle struct {
	*ArchiveFile
	mu     sync.Mutex
	reader iio.Reader
	closed bool
	pos    int64
	// readMu holds pos through a whole Read, so two at once on the handle don't both start at
	// pos and return the same bytes
	readMu sync.Mutex
}

// load returns the shared copy, joining it on first use. Callers use the reader it returns
// rather than reading h.reader again, which Close may set to nil meanwhile.
func (h *ArchiveFileHandle) load() (iio.Reader, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed {
		return nil, os.ErrClosed
	}
	if h.reader != nil {
		return h.reader, nil
	}
	r, err := h.acquire()
	if err != nil {
		return nil, err
	}
	h.reader = r
	return r, nil
}

func (h *ArchiveFileHandle) Read(p []byte) (int, error) {
	r, err := h.load()
	if err != nil {
		return 0, err
	}
	h.readMu.Lock()
	defer h.readMu.Unlock()
	h.mu.Lock()
	off := h.pos
	h.mu.Unlock()

	n, err := r.ReadAt(p, off)
	h.mu.Lock()
	h.pos = off + int64(n)
	h.mu.Unlock()
	if n > 0 && errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

func (h *ArchiveFileHandle) ReadAt(p []byte, off int64) (int, error) {
	r, err := h.load()
	if err != nil {
		return 0, err
	}
	return r.ReadAt(p, off)
}

func (h *ArchiveFileHandle) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	if h.reader == nil {
		return nil
	}
	h.reader = nil
	return h.release()
}
