package torrent

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // what BitTorrent names its pieces by
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent/metainfo"
)

// diskCopy is a torrent's files in a folder outside the mount, or on their way there. A file is
// written under a name of its own beside where it goes, and gets its real name once all of it
// is there and has been read back against the piece hashes.
type diskCopy struct {
	hash     string // the torrent's
	location string
	edges    string // the folder for whole pieces that files left out share with those written
	open     func(location string) (*os.Root, error)

	mu    sync.RWMutex // never held while the disk is used: the client asks intact with its lock held
	plan  *copyPlan    // nil until the torrent's metadata is known
	files map[int]*copyFile
	dirs  []string // the folders it made beneath location
	have  []byte   // a bit for each piece written
	bytes map[int]int64
	bad   []atomic.Bool // pieces found not to be there after all

	// sure are the pieces checked since their file's date changed, with the date it had then
	sure map[filePiece]int64

	stuck atomic.Int32 // reads the disk hasn't answered in time
}

type filePiece struct{ file, piece int }

// diskWait is how long the disk has to answer a read before it's taken for gone: more than one takes
// to spin up, and less than a read of the mount has, so that can still get the data from peers.
const diskWait = 15 * time.Second

type fileStage int

const (
	stagePart   fileStage = iota
	stageNaming           // getting its real name, which a crash can leave done or not
	stageDone
)

// copyFile is a file of the copy. Size and ModTime are what it had when it was finished, by which
// it's known to be the one written here.
type copyFile struct {
	Path    string    `json:"path"`
	Stage   fileStage `json:"stage,omitempty"`
	Size    int64     `json:"size,omitempty"`
	ModTime int64     `json:"mtime,omitempty"`
	Inode   uint64    `json:"inode,omitempty"`
	// Kept is whether the copy was finished with it, so that giving up on adding to that copy
	// leaves it.
	Kept bool `json:"kept,omitempty"`
	// Adopted is a file that was there before, and turned out to be the torrent's. It's someone
	// else's, so it's never removed.
	Adopted bool `json:"adopted,omitempty"`
}

func (f *copyFile) is(fi os.FileInfo) bool {
	return fi.Mode().IsRegular() && fi.Size() == f.Size && fi.ModTime().UnixNano() == f.ModTime
}

// redated reports whether a file is the one written here but for its date, which Radarr and Sonarr
// can change on theirs, a hard link to the same. What it holds may have changed with that, so it's
// only relied on once it's checked against the torrent's hashes.
func (f *copyFile) redated(fi os.FileInfo) bool {
	return f.Inode != 0 && fi.Mode().IsRegular() && fi.Size() == f.Size && inode(fi) == f.Inode && !f.is(fi)
}

// diskCopyRecord is a diskCopy as it's saved.
type diskCopyRecord struct {
	Location string            `json:"location"`
	Files    map[int]*copyFile `json:"files,omitempty"`
	Dirs     []string          `json:"dirs,omitempty"`
	Have     []byte            `json:"have,omitempty"`
}

func (d *diskCopy) record() *diskCopyRecord {
	d.mu.RLock()
	defer d.mu.RUnlock()
	r := &diskCopyRecord{Location: d.location, Files: map[int]*copyFile{}, Dirs: slices.Clone(d.dirs), Have: slices.Clone(d.have)}
	for i, f := range d.files {
		c := *f
		r.Files[i] = &c
	}
	return r
}

// setPlan gives the copy its torrent's layout, once.
func (d *diskCopy) setPlan(p *copyPlan) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.plan = p
	n := len(p.hashes)
	if len(d.have) != (n+7)/8 {
		d.have = make([]byte, (n+7)/8)
	}
	d.bad = make([]atomic.Bool, n)
	for i := range d.files {
		if i < 0 || i >= len(p.files) {
			delete(d.files, i)
		}
	}
	d.countLocked()
}

func (d *diskCopy) planned() *copyPlan {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.plan
}

// countLocked counts each file's written bytes from the pieces.
func (d *diskCopy) countLocked() {
	d.bytes = map[int]int64{}
	for i := range d.plan.hashes {
		if d.hasLocked(i) {
			for _, s := range d.plan.segments(i) {
				d.bytes[s.file] += s.n
			}
		}
	}
}

func (d *diskCopy) hasLocked(i int) bool { return d.have[i/8]&(1<<(i%8)) != 0 }

func (d *diskCopy) has(i int) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.hasLocked(i)
}

func (d *diskCopy) setHas(i int, has bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if has {
		d.bad[i].Store(false)
	}
	if d.hasLocked(i) == has {
		return
	}
	d.have[i/8] ^= 1 << (i % 8)
	for _, s := range d.plan.segments(i) {
		if has {
			d.bytes[s.file] += s.n
		} else {
			d.bytes[s.file] -= s.n
		}
	}
}

// file is a copy of what's known of a file, if it's part of the copy.
func (d *diskCopy) file(i int) (copyFile, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	f, ok := d.files[i]
	if !ok {
		return copyFile{}, false
	}
	return *f, true
}

func (d *diskCopy) setFile(i int, f copyFile) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.files == nil {
		d.files = map[int]*copyFile{}
	}
	d.files[i] = &f
}

// finished reports whether the copy has, or is about to have, a finished file of that name.
func (d *diskCopy) finished(name string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, f := range d.files {
		if f.Stage != stagePart && f.Path == name {
			return true
		}
	}
	return false
}

// adopted reports whether any of the files was there before.
func (d *diskCopy) adopted() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, f := range d.files {
		if f.Adopted {
			return true
		}
	}
	return false
}

// numbers are the copy's files, in order.
func (d *diskCopy) numbers() []int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var out []int
	for i := range d.files {
		out = append(out, i)
	}
	slices.Sort(out)
	return out
}

// written is how many of a file's bytes are there.
func (d *diskCopy) written(i int) int64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	f, ok := d.files[i]
	switch {
	case !ok || d.plan == nil:
		return 0
	case f.Stage == stageDone:
		return d.plan.files[i].length
	}
	return d.bytes[i]
}

// partPath is where a file is until it's finished: beside its real name, so that giving it that
// is a rename, and under the torrent's hash, so that no other file is mistaken for it.
// unwritten is how many bytes of the files being saved aren't written yet.
func (d *diskCopy) unwritten() int64 {
	p := d.planned()
	if p == nil {
		return 0
	}
	var n int64
	for _, i := range d.numbers() {
		n += p.files[i].length - d.written(i)
	}
	return n
}

func (d *diskCopy) partPath(i int, name string) string {
	return path.Join(path.Dir(name), fmt.Sprintf(".distribyted-%s-%d.part", d.hash[:12], i))
}

func local(p string) string { return filepath.FromSlash(p) }

// openFile opens a file of the copy for reading, wherever it is on the way to its real name. date is
// the one it has, if that's another than it was finished with (redated).
func (d *diskCopy) openFile(root *os.Root, i int) (file *os.File, date int64, err error) {
	f, ok := d.file(i)
	if !ok {
		return nil, 0, fs.ErrNotExist
	}
	if f.Stage != stageDone {
		part, err := root.Open(local(d.partPath(i, f.Path)))
		if !errors.Is(err, fs.ErrNotExist) {
			return part, 0, err
		}
		// finished between asking and opening
		if f, ok = d.file(i); !ok || f.Stage == stagePart {
			return nil, 0, err
		}
	}
	if file, err = root.Open(local(f.Path)); err != nil {
		return nil, 0, err
	}
	fi, err := file.Stat()
	switch {
	case err == nil && f.is(fi):
		return file, 0, nil
	case err == nil && f.redated(fi):
		return file, fi.ModTime().UnixNano(), nil
	}
	_ = file.Close()
	return nil, 0, fmt.Errorf("%s was changed since it was written: %w", f.Path, fs.ErrNotExist)
}

// whole reports whether every byte of the piece is in the copy's files, so that it needs no edge
// piece.
func (d *diskCopy) whole(segs []segment) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, s := range segs {
		if s.file >= 0 && d.files[s.file] == nil {
			return false
		}
	}
	return true
}

// holds reports whether any of the piece belongs in the copy's files.
func (d *diskCopy) holds(piece int) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return slices.ContainsFunc(d.plan.segments(piece), func(s segment) bool { return d.files[s.file] != nil })
}

// readAt reads b from off in the piece, back from the disk.
func (d *diskCopy) readAt(piece int, b []byte, off int64) (int, error) {
	p := d.planned()
	if off >= p.pieceSize(piece) {
		return 0, io.EOF
	}
	short := int64(len(b)) > p.pieceSize(piece)-off
	if short {
		b = b[:p.pieceSize(piece)-off]
	}
	segs := p.segments(piece)
	unsure, err := d.readSegments(piece, segs, b, off)
	if err != nil {
		return 0, err
	}
	if len(unsure) > 0 {
		if err := d.readSure(piece, segs, b, off); err != nil {
			return 0, err
		}
	}
	if short {
		return len(b), io.EOF
	}
	return len(b), nil
}

// readSure is readSegments for a piece of a file whose date changed: it reads all of the piece, and
// only gives what matches its hash.
func (d *diskCopy) readSure(piece int, segs []segment, b []byte, off int64) error {
	p := d.planned()
	all := make([]byte, p.pieceSize(piece))
	dates, err := d.readSegments(piece, segs, all, 0)
	if err != nil {
		return err
	}
	if sha1.Sum(all) != p.hashes[piece] { //nolint:gosec // as above
		return fmt.Errorf("piece %d was changed since it was written: %w", piece, fs.ErrNotExist)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sure == nil {
		d.sure = map[filePiece]int64{}
	}
	for file, date := range dates {
		d.sure[filePiece{file, piece}] = date
	}
	copy(b, all[off:])
	return nil
}

func (d *diskCopy) isSure(file, piece int, date int64) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.sure[filePiece{file, piece}] == date
}

// readSegments reads part of a piece from its files. unsure are those whose date changed since the
// piece was last checked, by that date.
func (d *diskCopy) readSegments(piece int, segs []segment, b []byte, off int64) (unsure map[int]int64, err error) {
	if !d.whole(segs) {
		return nil, d.readEdgeAt(piece, b, off)
	}
	root, err := d.open(d.location)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	for _, s := range segs {
		from, to := max(s.at, off), min(s.at+s.n, off+int64(len(b)))
		if from >= to {
			continue
		}
		part := b[from-off : to-off]
		if s.file < 0 {
			clear(part)
			continue
		}
		f, date, err := d.openFile(root, s.file)
		if err != nil {
			return nil, err
		}
		_, err = f.ReadAt(part, s.off+from-s.at)
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		if date != 0 && !d.isSure(s.file, piece, date) {
			if unsure == nil {
				unsure = map[int]int64{}
			}
			unsure[s.file] = date
		}
	}
	return unsure, nil
}

// unchanged reports whether a file whose date changed still holds what was written to it, all of it.
func (d *diskCopy) unchanged(root *os.Root, i int) bool {
	p := d.planned()
	if p == nil {
		return false
	}
	f, _, err := d.openFile(root, i)
	if err != nil {
		return false
	}
	defer f.Close()
	b, got := make([]byte, p.pieceLen), make([]byte, p.pieceLen)
	begin, end := p.pieces(i)
	for piece := begin; piece < end; piece++ {
		if !d.good(piece, b) {
			return false
		}
		// a piece shared with files left out was read from where it's kept whole, not from here
		for _, s := range p.segments(piece) {
			if s.file != i {
				continue
			}
			if _, err := f.ReadAt(got[:s.n], s.off); err != nil || !bytes.Equal(got[:s.n], b[s.at:s.at+s.n]) {
				return false
			}
		}
	}
	return true
}

// readEdgeAt reads a piece from those kept whole, which may be there from when other files were
// chosen.
func (d *diskCopy) readEdgeAt(piece int, b []byte, off int64) error {
	f, err := os.Open(filepath.Join(d.edges, d.planned().hash(piece)))
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.ReadAt(b, off)
	return err
}

// good reads a piece back and checks it against its hash.
func (d *diskCopy) good(piece int, buf []byte) bool {
	p := d.planned()
	b := buf[:p.pieceSize(piece)]
	n, err := d.readAt(piece, b, 0)
	return err == nil && n == len(b) && sha1.Sum(b) == p.hashes[piece] //nolint:gosec // as above
}

// copyPiece is a piece of a copy as the piece cache reads it. Everything but ReadAt must return at once,
// as the client asks with its lock held.
type copyPiece struct {
	d *diskCopy
	i int
}

func (c copyPiece) hash() metainfo.Hash { return c.d.planned().hashes[c.i] }

func (c copyPiece) Size() int64 { return c.d.planned().pieceSize(c.i) }
func (c copyPiece) Intact() bool {
	return c.d.has(c.i) && !c.d.bad[c.i].Load() && c.d.stuck.Load() == 0
}
func (c copyPiece) Distrust() { c.d.bad[c.i].Store(true) }

// ReadAt distrusts a piece that can't be read, so that the client finds it gone, as if it had been
// evicted, and downloads it again. So it does with one that isn't answered in time, and until it is,
// with every other: a disk can go away without its reads ever failing, as a network one does.
func (c copyPiece) ReadAt(b []byte, off int64) (int, error) {
	type result struct {
		n   int
		err error
	}
	buf := make([]byte, len(b)) // of its own, as a late read may still write to it
	res := make(chan result, 1)
	var late atomic.Int32
	go func() {
		n, err := c.d.readAt(c.i, buf, off)
		res <- result{n, err}
		if !late.CompareAndSwap(0, 1) {
			c.d.stuck.Add(-1)
		}
	}()
	timeout := time.NewTimer(diskWait)
	defer timeout.Stop()
	var r result
	select {
	case r = <-res:
	case <-timeout.C:
		c.d.stuck.Add(1)
		if !late.CompareAndSwap(0, 1) { // it was just in time
			c.d.stuck.Add(-1)
			r = <-res
			break
		}
		r.err = errDiskStuck
	}
	if r.err != nil && !errors.Is(r.err, io.EOF) {
		c.Distrust()
	}
	return copy(b, buf[:r.n]), r.err
}

var errDiskStuck = errors.New("the disk isn't answering")

// makeDirs makes the folders a file goes in, noting those that weren't there.
func (d *diskCopy) makeDirs(root *os.Root, name string) error {
	dir := path.Dir(name)
	if dir == "." {
		return nil
	}
	if err := d.makeDirs(root, dir); err != nil {
		return err
	}
	err := root.Mkdir(local(dir), 0o777) // the umask decides, as for any file other apps read
	switch {
	case err == nil:
		d.mu.Lock()
		d.dirs = append(d.dirs, dir)
		d.mu.Unlock()
		return nil
	case errors.Is(err, fs.ErrExist):
		return nil
	}
	return err
}

// openPart opens a file's part for writing, reporting whether it had to be made.
func (d *diskCopy) openPart(root *os.Root, i int, name string, size int64) (f *os.File, made bool, err error) {
	part := local(d.partPath(i, name))
	if fi, err := root.Lstat(part); err == nil {
		if fi.Mode().IsRegular() && fi.Size() == size {
			f, err = root.OpenFile(part, os.O_RDWR, 0)
			return f, false, err
		}
		if err := root.Remove(part); err != nil {
			return nil, false, err
		}
	}
	if err := d.makeDirs(root, name); err != nil {
		return nil, false, err
	}
	f, err = root.OpenFile(part, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return nil, false, err
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		_ = root.Remove(part)
		return nil, false, err
	}
	return f, true, nil
}

// saveEdge keeps a whole piece that a file left out shares, or it couldn't be checked, or read back
// by the mount.
func (d *diskCopy) saveEdge(piece int, data []byte) error {
	if err := os.MkdirAll(d.edges, 0o750); err != nil {
		return err
	}
	name := filepath.Join(d.edges, d.planned().hash(piece))
	if err := os.WriteFile(name+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(name+".tmp", name)
}

// takenName is why a file can't have its name: something else does.
type takenName struct {
	name  string
	other bool // another torrent's copy
}

func (t *takenName) Error() string { return t.name + " is there already" }

func (t *takenName) problem() error { return problemf(t, "%s is already there", path.Base(t.name)) }

// giveName gives a finished part its real name, unless there's a file there already.
func giveName(root *os.Root, part, name string) error {
	taken := &takenName{name: name}
	part, name = local(part), local(name)
	// a link never replaces what's there, where a rename would
	err := root.Link(part, name)
	if err == nil {
		return root.Remove(part)
	}
	if _, serr := root.Lstat(name); serr == nil {
		return taken.problem()
	} else if !errors.Is(serr, fs.ErrNotExist) {
		return serr
	}
	// not every filesystem has links
	return root.Rename(part, name)
}

// settle finds out whether a file that was getting its name when distribyted stopped got it.
func (d *diskCopy) settle(root *os.Root, i int) error {
	f, _ := d.file(i)
	if f.Stage != stageNaming {
		return nil
	}
	f.Stage = stagePart
	if fi, err := root.Lstat(local(f.Path)); err == nil && f.is(fi) {
		if err := ignoreMissing(root.Remove(local(d.partPath(i, f.Path)))); err != nil {
			return err
		}
		f.Stage = stageDone
	}
	d.setFile(i, f)
	return nil
}

// finished reports whether it's one of the files its copy was finished with.
func (f copyFile) finished() bool { return f.Kept && f.Stage == stageDone }

func (d *diskCopy) keptAny() bool {
	return slices.ContainsFunc(d.numbers(), func(i int) bool { f, _ := d.file(i); return f.finished() })
}

// trim takes the copy back to the files it was finished with, and reports whether there are any.
func (d *diskCopy) trim() (bool, error) {
	if !d.keptAny() {
		return false, nil
	}
	root, err := d.open(d.location)
	if err != nil {
		return true, err
	}
	defer root.Close()
	var errs []error
	for _, i := range d.numbers() {
		f, _ := d.file(i)
		if f.finished() {
			continue
		}
		errs = append(errs, d.removeFile(root, i, removeAll))
		d.mu.Lock()
		delete(d.files, i)
		d.mu.Unlock()
	}
	return true, errors.Join(errs...)
}

// removal is which of the files written for a torrent go when it does.
type removal int

const (
	removeUnfinished removal = iota
	// removeLinked is those too that have another name on the disk, which is what's left of them.
	removeLinked
	removeAll
)

// remove removes the copy's unfinished files and which of those written that nobody has changed
// since, then the folders it made that are now empty.
func (d *diskCopy) remove(which removal) error {
	root, err := d.open(d.location)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	d.settleDates(root, which)
	var errs []error
	for _, i := range d.numbers() {
		errs = append(errs, d.removeFile(root, i, which))
	}
	d.mu.RLock()
	dirs := slices.Clone(d.dirs)
	d.mu.RUnlock()
	slices.SortFunc(dirs, func(a, b string) int { return len(b) - len(a) })
	for _, dir := range dirs {
		// one that isn't empty stays
		if fi, err := root.Lstat(local(dir)); err == nil && fi.IsDir() {
			_ = root.Remove(local(dir))
		}
	}
	return errors.Join(errs...)
}

// settleDates has the files that only had their date changed be known by the new one, before any goes,
// as they share pieces.
func (d *diskCopy) settleDates(root *os.Root, which removal) {
	if which == removeUnfinished {
		return
	}
	for _, i := range d.numbers() {
		f, _ := d.file(i)
		if f.Stage != stageDone || f.Adopted {
			continue
		}
		fi, err := root.Lstat(local(f.Path))
		if err != nil || !f.redated(fi) || which == removeLinked && !linkedElsewhere(fi) || !d.unchanged(root, i) {
			continue
		}
		// that it's still this one is checked again when it's removed
		f.ModTime = fi.ModTime().UnixNano()
		d.setFile(i, f)
	}
}

func (d *diskCopy) removeFile(root *os.Root, i int, which removal) error {
	f, _ := d.file(i)
	if f.Adopted {
		return nil
	}
	if f.Stage != stageDone {
		if err := ignoreMissing(root.Remove(local(d.partPath(i, f.Path)))); err != nil {
			return err
		}
	}
	if f.Stage == stagePart || f.Stage == stageDone && which == removeUnfinished {
		return nil
	}
	fi, err := root.Lstat(local(f.Path))
	switch {
	case err != nil:
		return ignoreMissing(err)
	case f.Stage == stageDone && which == removeLinked && !linkedElsewhere(fi):
		return nil
	case f.is(fi):
		return root.Remove(local(f.Path))
	case f.Stage == stageNaming: // someone else's, which is why it didn't get its name
		return nil
	}
	return fmt.Errorf("left %s where it is: it was changed since it was written", f.Path)
}

func ignoreMissing(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
