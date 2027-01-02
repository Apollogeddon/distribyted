package fs

import (
	"io"
	iofs "io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Apollogeddon/distribyted/internal/iio"
)

// An archive can be split over several files of its torrent: a .rar with .r00 and on or
// .part1.rar and on, which the RAR reader asks for by name, and a .7z.001 and on, which is one
// .7z cut into pieces. The first file is opened as the folder, and the others stay files.

// siblings are the files of a torrent's folder, by name, for an archive to find its parts. Some
// can come later, once another torrent that has a file of the same name is removed.
type siblings struct {
	mu    sync.RWMutex
	files map[string]*torrentFile
}

func (s *siblings) add(f *torrentFile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[path.Base(f.path)] = f
}

// get is the file called name, or nil.
func (s *siblings) get(name string) *torrentFile {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.files[name]
}

func (s *siblings) all() map[string]*torrentFile {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.files)
}

func (s *siblings) len() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.files)
}

// folderFiles are a torrent's files, by folder.
type folderFiles map[string]*siblings

// add adds f to those of its folder, and returns them.
func (ff folderFiles) add(f *torrentFile) *siblings {
	dir := path.Dir(f.path)
	if ff[dir] == nil {
		ff[dir] = &siblings{files: map[string]*torrentFile{}}
	}
	ff[dir].add(f)
	return ff[dir]
}

func (ff folderFiles) has(p string) bool { return ff[path.Dir(p)].get(path.Base(p)) != nil }

// torrentFileOf is the torrent's file f is, or is a handle of, as a link to one is; or nil.
func torrentFileOf(f File) *torrentFile {
	switch f := f.(type) {
	case *torrentFile:
		return f
	case *torrentFileHandle:
		return f.torrentFile
	}
	return nil
}

// archiveExt is the kind of archive the file at p is, as GetSupportedFactories names them, or
// "" for one that's shown as the file it is.
func archiveExt(f File, p string) string {
	tf := torrentFileOf(f)
	if tf != nil && (tf.plainArchives || tf.laterPart()) {
		return ""
	}
	ext := strings.ToLower(path.Ext(p))
	if ext == ".001" && tf != nil {
		if inner := strings.ToLower(path.Ext(p[:len(p)-len(ext)])); inner == ".7z" || inner == ".zip" {
			return inner
		}
	}
	return ext
}

// partOf splits a name such as Set.part02.rar into what's before its number, and the number.
func partOf(name string) (stem string, n int, ok bool) {
	if !strings.EqualFold(path.Ext(name), ".rar") {
		return "", 0, false
	}
	name = name[:len(name)-len(".rar")]
	i := strings.LastIndex(strings.ToLower(name), ".part")
	if i < 0 {
		return "", 0, false
	}
	n, err := strconv.Atoi(name[i+len(".part"):])
	return name[:i], n, err == nil
}

// laterPart reports whether d is a part of a split .rar after its first, which only the first
// can open. With no first beside it, a name that ends in .part2.rar may be an archive's own.
func (d *torrentFile) laterPart() bool {
	stem, n, ok := partOf(path.Base(d.path))
	if !ok || n < 2 {
		return false
	}
	for name := range d.siblings.all() {
		if s, first, ok := partOf(name); ok && first == 1 && s == stem {
			return true
		}
	}
	return false
}

// oldPart reports whether name is a part of the split archive called first, named .r00, .r01 and
// on after the .rar.
func oldPart(first, name string) bool {
	stem, ok := strings.CutSuffix(name, path.Ext(name))
	ext := strings.ToLower(path.Ext(name))
	return ok && len(ext) == 4 && ext[1] >= 'r' && ext[1] <= 'z' && ext[2] >= '0' && ext[2] <= '9' &&
		ext[3] >= '0' && ext[3] <= '9' && stem == strings.TrimSuffix(first, path.Ext(first))
}

// askForEdges has the client download the start and end of every part of the split archive called
// first. Its listing needs them all, and would otherwise wait for one after another.
func (s *siblings) askForEdges(first string) {
	stem, _, split := partOf(first)
	for name, f := range s.all() {
		other, _, ok := partOf(name)
		if f.pieces == nil || name == first || !oldPart(first, name) && (!split || !ok || other != stem) {
			continue
		}
		begin, end := f.pieces.pieceRange(0, f.len)
		if begin < end {
			f.pieces.t.DownloadPieces(begin, begin+1)
			f.pieces.t.DownloadPieces(end-1, end)
		}
	}
}

// cutParts are the files of an archive cut into .001, .002 and on, d the first, or d alone.
func (d *torrentFile) cutParts() []*torrentFile {
	parts := []*torrentFile{d}
	stem, ok := strings.CutSuffix(path.Base(d.path), ".001")
	if !ok {
		return parts
	}
	for i := 2; ; i++ {
		n := strconv.Itoa(i)
		next := d.siblings.get(stem + "." + strings.Repeat("0", max(0, 3-len(n))) + n)
		if next == nil {
			return parts
		}
		parts = append(parts, next)
	}
}

// cutArchive lists an archive cut into parts, which it finds as it does.
type cutArchive struct {
	loader
	first *torrentFile
	r     *joinedReader
}

func (c *cutArchive) getFiles(iio.Reader, int64) (map[string]*ArchiveFile, error) {
	size := c.r.join(c.first.cutParts())
	return c.loader.getFiles(c.r, size)
}

func (c *cutArchive) parts() int { return c.first.siblings.len() }

// maxOpenParts is how many parts of a cut archive stay open with no read in them, each with the
// client downloading ahead of it: enough for a few entries to be read at once.
const maxOpenParts = 3

// joinedReader reads files one after another as one.
type joinedReader struct {
	mu     sync.Mutex
	parts  []*torrentFile
	open   []*openPart // the one read last, last
	pos    int64
	closed bool
}

type openPart struct {
	i     int
	h     *torrentFileHandle
	reads int // under way in it
}

// join has r read parts, and returns their size together.
func (r *joinedReader) join(parts []*torrentFile) (size int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.parts = parts
	for _, p := range parts {
		size += p.len
	}
	return size
}

func (r *joinedReader) ReadAt(p []byte, off int64) (n int, err error) {
	r.mu.Lock()
	parts := r.parts
	r.mu.Unlock()
	for i, part := range parts {
		if off >= part.len {
			off -= part.len
			continue
		}
		want := p[n:min(int64(len(p)), int64(n)+part.len-off)]
		m, err := r.readPart(i, part, want, off)
		n += m
		if m < len(want) {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return n, err
		}
		if n == len(p) {
			return n, nil
		}
		off = 0
	}
	return n, io.EOF
}

// readPart reads from a part without holding r, so a read that waits for peers doesn't hold up
// one in another part.
func (r *joinedReader) readPart(i int, part *torrentFile, p []byte, off int64) (int, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return 0, os.ErrClosed
	}
	at := slices.IndexFunc(r.open, func(o *openPart) bool { return o.i == i })
	var o *openPart
	if at >= 0 {
		o = r.open[at]
		r.open = slices.Delete(r.open, at, at+1)
	} else {
		o = &openPart{i: i, h: part.NewHandle()}
	}
	r.open = append(r.open, o)
	o.reads++
	r.mu.Unlock()

	n, err := o.h.ReadAt(p, off)

	r.mu.Lock()
	defer r.mu.Unlock()
	o.reads--
	r.closeIdle(maxOpenParts)
	return n, err
}

// closeIdle closes the parts read longest ago with no read in them, down to keep open.
func (r *joinedReader) closeIdle(keep int) {
	if r.closed {
		keep = 0
	}
	over := len(r.open) - keep
	r.open = slices.DeleteFunc(r.open, func(o *openPart) bool {
		if over <= 0 || o.reads > 0 {
			return false
		}
		over--
		_ = o.h.Close()
		return true
	})
}

func (r *joinedReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	pos := r.pos
	r.mu.Unlock()
	n, err := r.ReadAt(p, pos)
	r.mu.Lock()
	r.pos = pos + int64(n)
	r.mu.Unlock()
	if n > 0 {
		err = nil
	}
	return n, err
}

func (r *joinedReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for _, o := range r.open {
		if o.reads > 0 {
			_ = o.h.Close() // ends the read, which would wait for peers
		}
	}
	r.closeIdle(0)
	return nil
}

// volumes is the filesystem the RAR reader opens an archive's files from: the archive itself,
// and, for one in a torrent, the files beside it.
type volumes struct {
	name   string
	r      iio.Reader
	size   int64
	beside *siblings
}

func (v volumes) Open(name string) (iofs.File, error) {
	if name == v.name {
		// the archive's own reader stays open for the next read
		return &volume{ReadSeeker: iio.NewSeekerWrapper(v.r, v.size), name: name, size: v.size}, nil
	}
	tf := v.beside.get(name)
	if tf == nil {
		return nil, &iofs.PathError{Op: "open", Path: name, Err: iofs.ErrNotExist}
	}
	h := tf.NewHandle()
	return &volume{ReadSeeker: iio.NewSeekerWrapper(h, tf.len), name: name, size: tf.len, close: h.Close}, nil
}

// volume is one of those files, open.
type volume struct {
	io.ReadSeeker
	name  string
	size  int64
	close func() error
}

func (v *volume) Close() error {
	if v.close == nil {
		return nil
	}
	return v.close()
}

func (v *volume) Stat() (iofs.FileInfo, error) { return v, nil }
func (v *volume) Name() string                 { return v.name }
func (v *volume) Size() int64                  { return v.size }
func (v *volume) Mode() iofs.FileMode          { return 0o444 }
func (v *volume) ModTime() time.Time           { return time.Time{} }
func (v *volume) IsDir() bool                  { return false }
func (v *volume) Sys() any                     { return nil }
