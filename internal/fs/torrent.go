package fs

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Apollogeddon/distribyted/internal/iio"
	dlog "github.com/Apollogeddon/distribyted/internal/log"
	"github.com/anacrolix/missinggo/v2"
	"github.com/anacrolix/torrent"
	"github.com/rs/zerolog"
)

var _ Filesystem = &TorrentFS{}

type TorrentFS struct {
	mu sync.Mutex
	s  *storage
	ts map[string]Torrent
	// waiting holds a channel per torrent still waiting for its metadata, closed when
	// the torrent is removed so the goroutine waiting for it can stop
	waiting map[string]chan struct{}
	// unlisted holds, per torrent, the paths of its files that folders leave out. Guarded by mu.
	unlisted map[string]map[string]bool
	// hidden has the torrents with files whose names another torrent had first. Guarded by mu.
	hidden          map[string]bool
	folders         map[string]folderFiles // the files of each torrent shown, for its split archives
	readTimeout     int
	responsiveReads bool
	log             zerolog.Logger
	onFirstRead     func(hash, path string, sinceOpen time.Duration)
	onReadStart     func(hash string)
	onEvicted       func(hash string)
	onNearEnd       func(hash, path string, lead int64)
	plainArchives   bool
}

// ShowArchivesAsFiles shows each .zip, .rar and .7z as the file it is instead of a folder, here
// and wherever it's linked to. Like OnReadStart, it must be called before AddTorrent.
func (fs *TorrentFS) ShowArchivesAsFiles() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.plainArchives = true
}

// OnNearEnd registers a callback fired, once per run of play, when a read reaches nearEndPercent
// of a file of at least minNearEndFile, having played through minPlayedPercent of it: an
// episode that's nearly over, whose next one should be got ready, its first lead bytes
// (LeadFor). A smaller file counts once readThroughPercent of it was read. Like OnReadStart, it must be called before AddTorrent.
func (fs *TorrentFS) OnNearEnd(f func(hash, path string, lead int64)) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.onNearEnd = f
}

// OnFirstRead registers a callback fired at most once per file, the first
// time a read on it succeeds, with how long that took since the file was
// opened. Must be called before AddTorrent for any torrent whose files
// should be covered — addFiles copies the current callback onto each
// torrentFile it creates, so a call after AddTorrent has no effect on
// already-added torrents.
func (fs *TorrentFS) OnFirstRead(f func(hash, path string, sinceOpen time.Duration)) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.onFirstRead = f
}

// OnReadStart registers a callback fired whenever a handle starts reading a torrent's
// file, i.e. creates its reader, with the torrent's hash: the moment the torrent needs
// peers again after sitting unread. Like OnFirstRead, it must be called before AddTorrent.
func (fs *TorrentFS) OnReadStart(f func(hash string)) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.onReadStart = f
}

// OnEvicted registers a callback fired with the torrent's hash when a read finds that pieces it
// is about to need, which the client counted complete, were evicted from the piece cache: the
// torrent needs peers again, and may have let them all go. Like OnReadStart, it must be called
// before AddTorrent.
func (fs *TorrentFS) OnEvicted(f func(hash string)) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.onEvicted = f
}

func NewTorrent(readTimeout int, responsiveReads bool) *TorrentFS {
	return &TorrentFS{
		s:               newStorage(GetSupportedFactories()),
		ts:              make(map[string]Torrent),
		waiting:         make(map[string]chan struct{}),
		unlisted:        make(map[string]map[string]bool),
		hidden:          make(map[string]bool),
		folders:         make(map[string]folderFiles),
		readTimeout:     readTimeout,
		responsiveReads: responsiveReads,
		log:             dlog.Logger("torrent-fs"),
	}
}

func (fs *TorrentFS) AddTorrent(t Torrent) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	ih := t.InfoHash().HexString()
	fs.ts[ih] = t

	if t.Info() != nil {
		fs.addFiles(t)
		return
	}

	if _, ok := fs.waiting[ih]; ok {
		return // already waiting for this torrent's metadata
	}
	removed := make(chan struct{})
	fs.waiting[ih] = removed
	go func() {
		// a torrent removed before its metadata arrives never sends it
		select {
		case <-t.GotInfo():
		case <-removed:
			return
		}
		fs.mu.Lock()
		defer fs.mu.Unlock()
		// RemoveTorrent may have run while this waited for the lock
		if fs.waiting[ih] != removed {
			return
		}
		delete(fs.waiting, ih)
		fs.addFiles(t)
	}()
}

func (fs *TorrentFS) addFiles(t Torrent) {
	ih := t.InfoHash().HexString()
	delete(fs.hidden, ih)
	taken := 0
	folders := fs.folders[ih]
	if folders == nil {
		folders = folderFiles{}
		fs.folders[ih] = folders
	}
	var added []*torrentFile
	for _, file := range t.Files() {
		if f, ok := fs.s.Owned(file.Path()); ok {
			// its own file is there already when an app adds the same torrent again
			if !f.MatchHash(ih) {
				taken++
			}
			continue
		}
		if folders.has(file.Path()) {
			continue // the torrent names it twice
		}
		tf := &torrentFile{
			hash:        ih,
			file:        file,
			path:        file.Path(),
			readerFunc:  file.NewReader,
			len:         file.Length(),
			timeout:     fs.readTimeout,
			responsive:  fs.responsiveReads,
			stats:       &readStats{},
			onFirstRead: fs.onFirstRead,
			onReadStart: fs.onReadStart,
			onEvicted:   fs.onEvicted,
			onNearEnd:   fs.onNearEnd,
			pieces:      newPieceSync(file),
			log:         fs.log.With().Str(dlog.KeyPath, file.Path()).Logger(),
		}
		tf.plainArchives = fs.plainArchives
		if tf.pieces != nil {
			tf.readahead = readaheadFor(tf.pieces.pieceLen)
		}
		tf.SetIno(HashIno(ih + file.Path()))
		tf.siblings = folders.add(tf)
		added = append(added, tf)
	}
	// once all are known, as an archive looks for its other parts among them
	for _, tf := range added {
		if err := fs.s.Add(tf, tf.path); err != nil {
			fs.log.Error().Err(err).Str(dlog.KeyPath, tf.path).Msg("failed to register file in storage")
		}
	}
	if taken > 0 {
		fs.hidden[ih] = true
		fs.log.Warn().Str(dlog.KeyHash, ih).Int("files", taken).
			Msg("another torrent has files of the same name; these show once it's removed")
	}
}

// showHidden adds the files that a torrent just removed kept from showing.
func (fs *TorrentFS) showHidden() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, ih := range slices.Sorted(maps.Keys(fs.hidden)) {
		fs.addFiles(fs.ts[ih])
	}
}

func (fs *TorrentFS) RemoveTorrent(h string) {
	fs.log.Info().Str(dlog.KeyHash, h).Msg("removing torrent from filesystem")

	fs.mu.Lock()
	delete(fs.ts, h)
	if removed, ok := fs.waiting[h]; ok {
		close(removed)
		delete(fs.waiting, h)
	}
	delete(fs.unlisted, h)
	delete(fs.hidden, h)
	delete(fs.folders, h)
	fs.mu.Unlock()

	fs.s.RemoveByHash(h)
	fs.showHidden()
}

func (fs *TorrentFS) Open(filename string) (File, error) {
	f, err := fs.s.Get(filename)
	if err != nil {
		return nil, err
	}

	if tf, ok := f.(*torrentFile); ok {
		return tf.NewHandle(), nil
	}

	return f, nil
}

// Source returns the torrent's file that the archive opened as a folder at filename was
// opened from.
func (fs *TorrentFS) Source(filename string) (File, bool) {
	return fs.s.Source(filename)
}

// Unlist has folders leave out the torrent's files at paths, and list its others. A file left
// out still opens: links are made again from its path after a restart, and it may be playing.
func (fs *TorrentFS) Unlist(hash string, paths []string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(paths) == 0 {
		delete(fs.unlisted, hash)
		return
	}
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		set[clean(p)] = true
	}
	fs.unlisted[hash] = set
}

func (fs *TorrentFS) ReadDir(p string) (map[string]File, error) {
	files, err := fs.s.Children(p)
	if err != nil {
		return nil, err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	maps.DeleteFunc(files, func(name string, f File) bool {
		tf, ok := f.(*torrentFile)
		return ok && fs.unlisted[tf.hash][clean(path.Join(p, name))]
	})
	return files, nil
}

func (fs *TorrentFS) Link(oldpath, newpath string) error {
	f, err := fs.s.Get(oldpath)
	if err != nil {
		return err
	}

	return fs.s.Add(f, newpath)
}

func (fs *TorrentFS) Rename(oldpath, newpath string) error {
	f, err := fs.s.Get(oldpath)
	if err != nil {
		return err
	}

	if err := fs.s.Add(f, newpath); err != nil {
		return err
	}

	return fs.s.Remove(oldpath)
}

func (fs *TorrentFS) Mkdir(path string) error {
	return fs.s.Add(&Dir{}, path)
}

func (fs *TorrentFS) Rmdir(path string) error {
	f, err := fs.s.Get(path)
	if err != nil {
		return err
	}
	if !f.IsDir() {
		return os.ErrInvalid
	}

	return fs.s.Remove(path)
}

func (fs *TorrentFS) Create(path string) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.s.Add(NewMemoryFile(nil), path)
}

func (fs *TorrentFS) Remove(path string) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.s.Remove(path)
}

// reader is what torrentFileHandle talks to instead of a raw torrent.Reader,
// so concurrent Read/ReadAt/Close calls on one handle are actually
// serialized (torrent.Reader itself is documented "not safe for concurrent
// use") and a read that never returns from the underlying library can't
// block every other read on the same handle forever. See readAtWrapper's
// doc comment for the full story.
type reader interface {
	iio.Reader
	// abandoned reports whether this reader gave up on a previous read that
	// blew its hard deadline. Once true it stays true forever: the
	// abandoned goroutine still owns the underlying torrent.Reader and its
	// scratch buffer, so nothing else may ever touch them again.
	abandoned() bool
	// readFrom reads up to len(p) bytes at off, returning as soon as any arrive, as a
	// sequential Read does. The handle keeps the position, so a fresh reader that
	// replaces an abandoned one carries on where the last read stopped.
	readFrom(p []byte, off int64) (int, error)
}

// readStats counts abandoned/recovered/poisoned reads for one torrentFile,
// shared across every handle opened on it (see addFiles). abandoned minus
// recovered is the number of goroutines currently still stuck inside the
// underlying torrent library for this file — otherwise invisible.
type readStats struct {
	abandoned atomic.Int64
	recovered atomic.Int64
	poisoned  atomic.Int64

	// firstReadReported guards the one-time OnFirstRead callback (see
	// torrentFile.onFirstRead) so it fires at most once per file, ever,
	// regardless of how many handles are opened on it.
	firstReadReported atomic.Bool
}

// ErrReadTimeout is returned when a read makes no progress within its
// configured timeout. errReaderAbandoned is returned by a wrapper that has
// already given up on an earlier stuck read and can never be used again —
// torrentFileHandle.Read/ReadAt handle it by transparently retrying once on
// a freshly created reader.
var (
	ErrReadTimeout     = errors.New("torrent read exceeded its deadline")
	errReaderAbandoned = errors.New("torrent reader abandoned after a stuck read")
)

const stallHeartbeat = 10 * time.Second

const (
	stateRunning int32 = iota
	stateDone
	stateAbandoned
)

// readAtWrapper serializes access to a torrent.Reader and enforces a hard,
// caller-controlled wall-clock deadline on every read.
//
// This exists because torrent.Reader (anacrolix/torrent v1.61.0) cannot be
// trusted to honour context cancellation once its internal storage-read
// retry loop has been entered: reader.go's readAt retries a failed read up
// to 3 times, and — when the torrent's storage reports a capacity (true for
// every torrent in this deployment; see cmd/distribyted/main.go's capFunc,
// added for exactly this reason per docs/content/docs/benchmarking.md) — recurses back
// into itself with no delay and no retry cap if all 3 fail (its own
// comment: "this might cause us to get stuck if we retry for any error").
// Worse, once a caller-supplied context is cancelled, every later
// recursion sees an already-closed ctx.Done() and returns instantly,
// turning the retry into a zero-delay, permanently CPU-pinned recursion —
// Go doesn't optimize tail calls, so every recursion adds a stack frame,
// and the goroutine's stack grows without bound until the process OOMs.
// This was the confirmed root cause of a production OOMKilled crash.
//
// The fix has two parts. First, this wrapper never hands the underlying
// reader a context tied to our own deadline (see ReadContext) — a read
// that legitimately stalls (e.g. a piece the storage's cache evicted out
// from under it) then just parks correctly instead of spinning. Second,
// because that alone doesn't guarantee the underlying call returns (a
// torrent that has genuinely lost all its peers can still legitimately
// block forever, waiting for data that will never arrive), every read runs
// in its own goroutine and this wrapper enforces the deadline itself via
// select, abandoning (not killing — Go cannot kill a goroutine) a read
// that doesn't finish in time.
//
// Neither part stops a piece that storage says is complete while every read of it fails:
// that retries without ever parking. torrent.GuardReads, around the storage, slows those
// reads and then marks the piece incomplete, so the read parks waiting for a download.
//
// A parked read wakes with an error when its torrent is dropped or the client closed, and then
// recurses the same way, overflowing its stack within a second and killing the process.
// Deleting a torrent that wouldn't play (from the UI, or an *arr app through the qBittorrent
// API) did exactly that to its abandoned reads. So every read counts itself in flight
// (inflight.go), and DropWhenIdle drops a torrent only once none is. The client itself is
// closed only at exit, with os.Exit straight after.
//
// Once abandoned, the wrapper is permanently dead: the abandoned goroutine
// still owns the underlying torrent.Reader and the scratch buffer it was
// reading into (reusing either while that goroutine might still be inside
// ReadContext, which does unsynchronized field writes, is a real data
// race, not a theoretical one — and writing into a caller-owned buffer
// after the call returns would corrupt a recycled FUSE kernel buffer), so
// every access after abandonment goes through sem/deadFlag rather than
// ever touching r or buf directly. torrentFileHandle.load() detects a dead
// wrapper and builds a fresh one on the next call.
type readAtWrapper struct {
	r       torrent.Reader
	hash    string // the torrent's, to count library reads in flight (inflight.go); "" in tests
	timeout time.Duration
	log     zerolog.Logger
	stats   *readStats
	// local reads data the client already has straight from storage, on the caller's goroutine.
	// Handing a read to another goroutine, which only a read that waits on the network needs,
	// costs a FUSE thread about 90 µs, and halved FUSE throughput. nil in tests.
	local localReading
	// ahead is how far past a read the client should download now; nil keeps what local reads
	// from moving it, as in tests.
	ahead func() int64
	// aimed is where keepAhead last had the client download from, under sem.
	aimed aim

	// sem guards r and buf: whoever holds it exclusively owns the read
	// head. A channel instead of a sync.Mutex because acquisition needs to
	// be abandonable on our own deadline, not just blocking — see doRead.
	// It is never released once the wrapper is marked dead: that is what
	// guarantees nobody else can ever touch r/buf again.
	sem chan struct{}
	buf []byte

	closedFlag atomic.Bool
	deadFlag   atomic.Bool
	deadCh     chan struct{}
	closeOnce  sync.Once
}

func newReadAtWrapper(r torrent.Reader, timeout time.Duration, stats *readStats, l zerolog.Logger) reader {
	if r == nil {
		return nil
	}
	return &readAtWrapper{
		r:       r,
		timeout: timeout,
		log:     l,
		stats:   stats,
		sem:     make(chan struct{}, 1),
		deadCh:  make(chan struct{}),
	}
}

func (rw *readAtWrapper) abandoned() bool { return rw.deadFlag.Load() }

type readResult struct {
	n   int
	err error
}

// doRead performs one read, seeking first if seek is true (ReadAt) or
// continuing from the underlying reader's own position otherwise (Read).
// It returns ErrReadTimeout if rw.timeout elapses without forward progress,
// abandoning the underlying read rather than waiting for it.
//
// min distinguishes the two callers' different contracts: io.ReaderAt (used
// by ReadAt) must return exactly len(p) bytes or an error — a short read is
// itself an error — so ReadAt passes min = len(p), retrying until it's
// filled the buffer. Plain io.Reader (used by Read) is explicitly allowed
// to return fewer bytes than requested with a nil error; forcing it through
// the same len(p) contract turned an ordinary end-of-file partial read into
// a spurious io.ErrUnexpectedEOF, so Read passes min = 1: return as soon as
// there's any forward progress, and let the caller's next Read observe EOF
// on a subsequent call the normal way.
func (rw *readAtWrapper) doRead(p []byte, off int64, seek bool, min int) (int, error) {
	if rw.closedFlag.Load() {
		return 0, io.EOF
	}
	if rw.deadFlag.Load() {
		rw.stats.poisoned.Add(1)
		return 0, errReaderAbandoned
	}

	acquireTimer := time.NewTimer(rw.timeout)
	select {
	case rw.sem <- struct{}{}:
		acquireTimer.Stop()
	case <-rw.deadCh:
		acquireTimer.Stop()
		return 0, errReaderAbandoned
	case <-acquireTimer.C:
		return 0, ErrReadTimeout
	}

	if rw.closedFlag.Load() {
		<-rw.sem
		return 0, io.EOF
	}

	if seek {
		// before the seek, which has the client stop downloading ahead until a read waits on it
		if rw.local != nil {
			if n, ok, err := rw.readLocal(p, off); ok {
				return n, err
			}
		}
		if _, err := rw.r.Seek(off, io.SeekStart); err != nil {
			<-rw.sem
			rw.log.Error().Err(err).Int64("off", off).Msg("Seek failed")
			return 0, err
		}
	}
	rw.aimed = aim{}

	if cap(rw.buf) < len(p) {
		rw.buf = make([]byte, len(p))
	}
	buf := rw.buf[:len(p)]

	start := time.Now()
	res := make(chan readResult, 1)
	prog := make(chan struct{}, 1)
	var state atomic.Int32

	if rw.hash != "" {
		libraryReadStarted(rw.hash)
	}
	go func() {
		n, err := readAtLeast(rw.r, buf, min, prog)
		if rw.hash != "" {
			libraryReadEnded(rw.hash)
		}
		if state.CompareAndSwap(stateRunning, stateDone) {
			res <- readResult{n, err}
			return
		}
		// Lost the race: doRead already abandoned this read on its
		// deadline. We now permanently own r and buf.
		rw.stats.recovered.Add(1)
		rw.log.Warn().Int64("off", off).
			Int64("recovered_total", rw.stats.recovered.Load()).
			Msg("abandoned torrent read finally returned; closing its reader")
		rw.closeOnce.Do(func() { _ = rw.r.Close() })
		// sem stays held once abandoned, so nothing else can be using local
		if rw.local != nil {
			rw.local.close()
		}
	}()

	deadline := time.NewTimer(rw.timeout)
	defer deadline.Stop()
	heartbeat := time.NewTimer(stallHeartbeat)
	defer heartbeat.Stop()

	for {
		select {
		case r := <-res:
			// copy out before releasing sem: the next read on this handle reuses buf
			n := copy(p, buf[:r.n])
			<-rw.sem
			rw.logSlow(off, len(p), time.Since(start), false)
			if r.err != nil && !errors.Is(r.err, io.EOF) {
				rw.log.Error().Err(r.err).Int64("off", off).
					Float64("duration_sec", time.Since(start).Seconds()).
					Msg("ReadAt failed")
			}
			return n, r.err

		case <-prog:
			if !deadline.Stop() {
				<-deadline.C
			}
			deadline.Reset(rw.timeout)

		case <-heartbeat.C:
			rw.log.Warn().
				Int64("off", off).
				Float64("elapsed", time.Since(start).Seconds()).
				Msg("ReadAt still waiting for data (stall heartbeat)")
			heartbeat.Reset(stallHeartbeat)

		case <-deadline.C:
			if !state.CompareAndSwap(stateRunning, stateAbandoned) {
				// The worker finished in the tiny window between the timer
				// firing and us handling it — take its result rather than
				// abandoning a read that actually succeeded.
				r := <-res
				n := copy(p, buf[:r.n])
				<-rw.sem
				return n, r.err
			}
			rw.markDead(off, len(p), time.Since(start))
			return 0, ErrReadTimeout
		}
	}
}

// localReading reads data the client already has, reporting whether it could (localReader).
type localReading interface {
	read(p []byte, off int64) (n int, ok bool, err error)
	close()
}

// readLocal tries local, holding sem as doRead does, and releases sem only if it read: a read it
// couldn't do carries on through doRead's own path, which still holds sem.
func (rw *readAtWrapper) readLocal(p []byte, off int64) (int, bool, error) {
	start := time.Now()
	if rw.hash != "" {
		libraryReadStarted(rw.hash)
	}
	n, ok, err := rw.local.read(p, off)
	if rw.hash != "" {
		libraryReadEnded(rw.hash)
	}
	if ok {
		rw.keepAhead(off + int64(n))
		<-rw.sem
		rw.logSlow(off, len(p), time.Since(start), true)
	}
	return n, ok, err
}

// aimStep is how far local reads go on before the client is told where they've got to. It's no
// longer than the smallest readahead's half, so the window never runs out in between.
const aimStep = minReadahead / 2

// aim is a window the client was given: ahead bytes, for reads in the step-th aimStep of the file.
type aim struct{ step, ahead int64 }

// gone is a context that's over, so a read with it returns what's there and never waits.
var gone = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// keepAhead has the client go on downloading ahead of pos, where reads that never reach it have
// got to. It only downloads ahead of its own reads, and stops at a seek, so a file played from
// what's on disk had nothing more asked for until a read ran out of data. The client reads the
// byte before pos, which is on disk, as that's what moves its window.
func (rw *readAtWrapper) keepAhead(pos int64) {
	if rw.ahead == nil || pos <= 0 {
		return
	}
	to := aim{pos / aimStep, rw.ahead()}
	if to.ahead <= 0 || to == rw.aimed {
		return
	}
	rw.aimed = to
	if _, err := rw.r.Seek(pos-1, io.SeekStart); err != nil {
		return
	}
	var b [1]byte
	_, _ = rw.r.ReadContext(gone, b[:])
	rw.r.SetContext(context.Background())
}

// slowRead is how long a read may take before it's logged: well under a player's buffer, but
// long enough that it isn't noise.
const slowRead = 2 * time.Second

// logSlow warns only for data already on disk. A player reading ahead waits, once per piece, for
// the whole piece to download and verify: seconds with large pieces, and normal (stall heartbeat
// covers a read that's really stuck).
func (rw *readAtWrapper) logSlow(off int64, n int, elapsed time.Duration, local bool) {
	if elapsed < slowRead {
		return
	}
	ev := rw.log.Debug()
	if local {
		ev = rw.log.Warn()
	}
	ev.Int64("off", off).Int("len", n).Float64("elapsed", elapsed.Seconds()).Bool("local", local).
		Msg("slow read")
}

// markDead permanently poisons the wrapper. Called at most once: only the
// single goroutine holding sem can ever reach this, and sem is never
// released afterward, so no other doRead call can race it here.
func (rw *readAtWrapper) markDead(off int64, length int, elapsed time.Duration) {
	rw.deadFlag.Store(true)
	close(rw.deadCh)
	rw.stats.abandoned.Add(1)
	recordAbandoned(time.Now())
	rw.log.Error().
		Int64("off", off).
		Int("len", length).
		Float64("elapsed", elapsed.Seconds()).
		Int64("abandoned_total", rw.stats.abandoned.Load()).
		Msg("read exceeded hard deadline; abandoning underlying torrent reader")
}

// ReadAt fills p or fails. Running out of file part way is io.EOF, as io.ReaderAt
// requires, not the io.ErrUnexpectedEOF readAtLeast reports.
func (rw *readAtWrapper) ReadAt(p []byte, off int64) (int, error) {
	n, err := rw.doRead(p, off, true, len(p))
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return n, err
}

func (rw *readAtWrapper) readFrom(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// seeking to where the reader already is changes nothing, so a run of reads keeps
	// its readahead
	return rw.doRead(p, off, true, 1)
}

func (rw *readAtWrapper) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return rw.doRead(p, 0, false, 1)
}

// ReadContext honours ctx only for an already-cancelled check up front —
// once a read is underway it is governed solely by rw.timeout. See the
// type doc comment for why handing a caller's context down to the
// underlying torrent.Reader is exactly the bug this wrapper exists to
// avoid.
func (rw *readAtWrapper) ReadContext(ctx context.Context, p []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return rw.Read(p)
}

// readAtLeast reads from r until buf has min bytes, EOF, or a permanent
// error. It never times out on its own — the caller (doRead) owns the
// deadline and abandons the calling goroutine if this doesn't return in
// time — but it does report forward progress on prog after every partial
// read, non-blocking, so the caller can extend its deadline accordingly.
func readAtLeast(r missinggo.ReadContexter, buf []byte, min int, prog chan<- struct{}) (n int, err error) {
	if len(buf) < min {
		return 0, io.ErrShortBuffer
	}
	for n < min && err == nil {
		var nn int
		nn, err = r.ReadContext(context.Background(), buf[n:])
		n += nn
		if nn > 0 && prog != nil {
			select {
			case prog <- struct{}{}:
			default:
			}
		}
	}
	if n >= min {
		err = nil
	} else if n > 0 && errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return
}

// Close waits for any in-flight read to finish or hit its own deadline
// (never longer — every read self-terminates), then closes the underlying
// reader exactly once. If the in-flight read is abandoned while Close is
// waiting, Close returns immediately: the abandoned goroutine owns the
// underlying reader now, and closing it here would race that goroutine's
// own use of it.
func (rw *readAtWrapper) Close() error {
	if rw.closedFlag.Swap(true) {
		return nil
	}
	if rw.deadFlag.Load() {
		return nil
	}

	select {
	case rw.sem <- struct{}{}:
		defer func() { <-rw.sem }()
		if rw.deadFlag.Load() {
			return nil
		}
		if rw.local != nil {
			rw.local.close()
		}
		var err error
		rw.closeOnce.Do(func() { err = rw.r.Close() })
		return err
	case <-rw.deadCh:
		return nil
	}
}

var _ File = &torrentFile{}

type torrentFile struct {
	BaseFile
	hash        string
	file        *torrent.File
	path        string
	readerFunc  func() torrent.Reader
	len         int64
	timeout     int
	responsive  bool
	stats       *readStats
	onFirstRead func(hash, path string, sinceOpen time.Duration)
	onReadStart func(hash string)
	onEvicted   func(hash string)
	onNearEnd   func(hash, path string, lead int64)
	pieces      *pieceSync // nil when the file has no real torrent, as in tests
	// readahead is how far ahead of a read the client downloads (readaheadFor)
	readahead int64
	// asked is the Preparation last asked for, shared by every handle and link to the file
	asked atomic.Int32
	// askedLead is the Request.Lead last asked for
	askedLead atomic.Int64
	// siblings are the files of its folder, itself among them (volumes.go)
	siblings *siblings
	// plainArchives is set where archives are shown as files (ShowArchivesAsFiles)
	plainArchives bool
	// run is the file's run of reads across its handles (activity.go)
	run fileRun
	log zerolog.Logger
}

func (d *torrentFile) NewHandle() *torrentFileHandle {
	h := &torrentFileHandle{
		torrentFile: d,
		openedAt:    time.Now(),
		syncedPiece: -1,
	}
	h.probing.Store(probeReadahead.Load())
	return h
}

func (d *torrentFile) Size() int64 {
	return d.len
}

func (d *torrentFile) IsDir() bool {
	return false
}

func (d *torrentFile) Close() error {
	return nil
}

func (d *torrentFile) Read(p []byte) (n int, err error) {
	return 0, io.EOF
}

func (d *torrentFile) ReadAt(p []byte, off int64) (n int, err error) {
	return 0, io.EOF
}

func (d *torrentFile) MatchHash(hash string) bool {
	return d.hash == hash
}

func (d *torrentFile) Hash() string {
	return d.hash
}

var _ File = &torrentFileHandle{}

type torrentFileHandle struct {
	*torrentFile
	reader reader
	// ahead is the client's reader under reader, whose readahead widens (widen)
	ahead torrent.Reader
	// probing is set while the handle's readahead is held back, until its reads go on in
	// order far enough to be played (probeReadahead)
	probing atomic.Bool
	// playing is set while its reads go on in order, so its readahead is playAhead
	playing atomic.Bool
	mu      sync.Mutex
	closed  bool
	pos     int64 // where the next Read starts
	// readMu holds pos through a whole Read, so two at once on the handle don't both start at
	// pos and return the same bytes
	readMu   sync.Mutex
	openedAt time.Time
	// syncedPiece is the piece the last read started in, whose readahead was checked for
	// evicted pieces (see pieceSync)
	syncedPiece int
	// act is what the dashboard shows of the handle's reads (activity.go), made on its first
	act *handleActivity
	// quiet marks a handle distribyted reads through itself, whose reads aren't playing
	quiet bool
}

// syncAhead checks the pieces a read at off and its readahead will need for ones the piece cache
// evicted, once per piece a run of reads enters, so the client downloads them again before the
// read gets there, and tells onEvicted when there were any.
func (h *torrentFileHandle) syncAhead(off int64, n int) {
	if h.pieces == nil {
		return
	}
	piece := h.pieces.pieceAt(off)
	h.mu.Lock()
	if piece == h.syncedPiece {
		h.mu.Unlock()
		return
	}
	h.syncedPiece = piece
	h.mu.Unlock()
	if h.pieces.sync(off, int64(n)+h.currentReadahead()) {
		h.log.Debug().Int64("off", off).Msg("pieces ahead were evicted from the cache; downloading them again")
		if h.onEvicted != nil {
			h.onEvicted(h.hash)
		}
	}
}

// reportFirstRead fires torrentFile.onFirstRead at most once per file
// (guarded by the CAS on stats.firstReadReported, shared across every
// handle opened on this file), with how long it took from this specific
// handle's Open to its first successfully-read byte.
func (h *torrentFileHandle) reportFirstRead() {
	if h.onFirstRead == nil {
		return
	}
	if !h.stats.firstReadReported.CompareAndSwap(false, true) {
		return
	}
	h.onFirstRead(h.hash, h.path, time.Since(h.openedAt))
}

// load returns the current reader, creating it on first call, or nil if the
// handle has been closed. The caller must use only the returned value for
// the rest of its operation — never re-read h.reader afterward — since a
// concurrent Close() nils h.reader at any time. Re-reading the field later
// (a previously-fixed bug here) let Close() race between a caller's
// nil-check and its use, causing a nil-interface panic on the following
// method call.
//
// The closed flag (rather than just checking h.reader == nil) exists so
// that once Close() has run, load() can never reconstruct a fresh reader
// behind it: without it, a Read/ReadAt racing after Close() would see
// h.reader == nil — indistinguishable from "not yet loaded" — and silently
// reopen a new underlying torrent reader for an already-closed handle.
//
// load() also discards and replaces a reader that has abandoned a stuck
// read (readAtWrapper.abandoned()): that reader is permanently dead — its
// underlying torrent.Reader and scratch buffer now belong to whatever
// goroutine it abandoned, forever — so it must never be returned again,
// but the handle itself should keep working via a freshly created one.
// This does not reintroduce the nil-race above: the check happens inside
// load() under h.mu, load() still returns a single value, and a stale
// abandoned reference a caller might still be holding can neither
// nil-deref (no field on it is ever nil'd) nor block (it returns
// errReaderAbandoned from an atomic load) — strictly safer than the
// original failure mode.
//
// readahead is a static prefetch window applied to every newly opened
// torrent.Reader (see load() below). Left unset, torrent.Reader's default
// readahead function computes readahead as (current position - contiguous
// read start position) — i.e. it starts at *zero* on every fresh Open/Seek
// and only grows as a read continues contiguously. That default is exactly
// why a freshly opened stream is slow to start: the first read gets almost
// no prefetch and has to wait piece-by-piece. A modest static window fixes
// the cold-start case without being so large that briefly-opened files
// (e.g. a media server probing container headers) waste bandwidth
// prefetching data nobody reads, or that multiple simultaneously-open files
// starve each other for swarm bandwidth.
//
// Tried and reverted: swapping this for a SetReadaheadFunc that grows the
// window with contiguous progress (up to a ceiling) to help sustained
// throughput. Measured no improvement on sequential throughput, and a
// statistically significant time-to-first-byte regression (+67% cable,
// +27% DSL) — the per-call function invocation this requires runs under the
// client-wide lock on every Read/Seek, unlike a plain static field read.
// See docs/content/docs/benchmarking.md.
//
// The window is a file's piece length, from minReadahead to maxReadahead, still set once per
// reader. Smaller than a piece, it asked for the next piece only once a read was within 4 MB of
// it, so with the 16 MiB pieces of most films a player waited at every piece boundary for a
// whole piece to download, with a few seconds of buffer.
const (
	minReadahead = 4 * 1024 * 1024
	maxReadahead = 64 * 1024 * 1024
)

// readaheadFor is the readahead for a torrent whose pieces are pieceLen long, or minReadahead
// for a file with no torrent, as in tests.
func readaheadFor(pieceLen int64) int64 {
	return min(max(pieceLen, minReadahead), maxReadahead)
}

// probeReadahead holds a handle's readahead back until its reads go on in order for
// widenAfter: a library app reading a file's headers and seeking through it downloads only
// the pieces it reads, while a player gets the whole window before its first piece runs out.
// A piece is still downloaded whole, so before widening each read waits for the piece it's in.
var probeReadahead atomic.Bool

// widenAfter is how far a handle reads in order before its readahead widens: past what ffprobe
// and a library scanner read of a file's start, and well inside the start a link prepares.
const widenAfter = 8 << 20

// SetProbeReadahead turns probeReadahead on or off for handles opened after.
func SetProbeReadahead(on bool) { probeReadahead.Store(on) }

// A file that's being played, having been read in order for widenAfter, is downloaded further
// ahead: a fraction of it, so a few minutes of a film or an episode. Peers send in bursts and come
// and go, and one piece ahead, a few seconds of an episode with small pieces, ran out in between.
const (
	playAheadPart = 20 // one part in so many
	minPlayAhead  = 32 << 20
	maxPlayAhead  = 256 << 20
	// cachePart is how much of the cache one file's play ahead can take, one part in so many, so
	// what was downloaded isn't evicted before it's played.
	cachePart = 8
)

var playAheadLimit atomic.Int64

// SetPlayAheadCache has play download no further ahead than a cache of size bytes has room for;
// 0 is a cache without a limit.
func SetPlayAheadCache(size int64) { playAheadLimit.Store(max(size, 0) / cachePart) }

// playAhead is how far ahead of play the file is downloaded.
func (d *torrentFile) playAhead() int64 {
	ahead := min(max(d.len/playAheadPart, minPlayAhead), maxPlayAhead)
	if limit := playAheadLimit.Load(); limit > 0 {
		ahead = min(ahead, limit)
	}
	return max(ahead, d.readaheadLen())
}

// currentReadahead is the handle's readahead now: none past the piece being read while it's
// probing, further ahead once it's playing, and the file's readahead otherwise.
func (h *torrentFileHandle) currentReadahead() int64 {
	switch {
	case h.playing.Load():
		return h.playAhead()
	case h.probing.Load():
		return 0
	}
	return h.readaheadLen()
}

// widenIfPlaying gives the handle its readahead for play once its reads have gone on in order
// for widenAfter, and the usual one again once they jump, when what's wanted next isn't known.
func (h *torrentFileHandle) widenIfPlaying(a *handleActivity) {
	playing := a.sequential() >= widenAfter
	if h.playing.Load() == playing {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.playing.CompareAndSwap(!playing, playing) {
		return
	}
	h.probing.Store(false)
	// an abandoned reader's client reader belongs to the read it gave up on
	if h.ahead != nil && h.reader != nil && !h.reader.abandoned() {
		h.ahead.SetReadahead(h.currentReadahead())
	}
}

func (d *torrentFile) readaheadLen() int64 {
	if d.readahead > 0 {
		return d.readahead
	}
	return minReadahead
}

// responsive (torrentFile.responsive, set from config.TorrentGlobal.ResponsiveReads)
// controls torrent.Reader.SetResponsive(): a read normally waits for its
// covering piece to finish downloading AND pass hash verification before
// returning. Responsive mode returns as soon as the covering chunks have
// arrived, skipping that wait — faster, especially with large piece
// lengths, but the returned bytes have not yet been confirmed to match the
// torrent's hash. Off by default for that reason; see docs/content/docs/benchmarking.md
// for the measured latency trade-off.

func (h *torrentFileHandle) load() reader {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	if h.reader != nil && h.reader.abandoned() {
		h.log.Warn().Msg("discarding abandoned torrent reader; a fresh one will be created")
		h.reader = nil
	}
	if h.reader == nil {
		if h.onReadStart != nil {
			h.onReadStart(h.hash)
		}
		r := h.readerFunc()
		h.ahead = r
		if r != nil {
			r.SetReadahead(h.currentReadahead())
			if h.responsive {
				r.SetResponsive()
			}
		}
		h.reader = newReadAtWrapper(r, time.Duration(h.timeout)*time.Second, h.stats, h.log)
		if rw, ok := h.reader.(*readAtWrapper); ok {
			rw.hash = h.hash
			if h.pieces != nil {
				rw.local = h.pieces.newLocalReader()
				rw.ahead = h.currentReadahead
			}
		}
	}
	return h.reader
}

// Read and ReadAt retry exactly once, and only when the reader load()
// handed back turns out to have been poisoned by a stuck read (possibly
// from a concurrent caller sharing this same handle) — never on the
// caller's own ErrReadTimeout, which must be surfaced immediately rather
// than spend a second deadline.
func (h *torrentFileHandle) Read(p []byte) (n int, err error) {
	r := h.load()
	if r == nil {
		return 0, io.EOF
	}
	h.readMu.Lock()
	defer h.readMu.Unlock()
	h.mu.Lock()
	off := h.pos
	h.mu.Unlock()
	h.syncAhead(off, len(p))
	act := h.activity()
	act.start()
	n, err = r.readFrom(p, off)
	if errors.Is(err, errReaderAbandoned) {
		if r2 := h.load(); r2 != nil && r2 != r {
			n, err = r2.readFrom(p, off)
		}
	}
	act.done(off, n)
	h.widenIfPlaying(act)
	if n > 0 {
		h.mu.Lock()
		h.pos = off + int64(n)
		h.mu.Unlock()
		h.reportFirstRead()
	}
	return n, err
}

func (h *torrentFileHandle) ReadAt(p []byte, off int64) (n int, err error) {
	defer func() {
		// io.EOF only at the file's end: data stopping short of it is missing, not done
		if errors.Is(err, io.EOF) && off+int64(n) < h.len {
			err = io.ErrUnexpectedEOF
		}
	}()
	r := h.load()
	if r == nil {
		return 0, io.EOF
	}
	h.syncAhead(off, len(p))
	act := h.activity()
	act.start()
	n, err = r.ReadAt(p, off)
	if errors.Is(err, errReaderAbandoned) {
		if r2 := h.load(); r2 != nil && r2 != r {
			n, err = r2.ReadAt(p, off)
		}
	}
	act.done(off, n)
	h.widenIfPlaying(act)
	if n > 0 {
		h.reportFirstRead()
	}
	return n, err
}

func (h *torrentFileHandle) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	h.forgetActivity()
	if h.reader != nil {
		err := h.reader.Close()
		h.reader = nil
		return err
	}
	return nil
}
