package fs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/types/infohash"
	"github.com/rs/zerolog"

	"github.com/stretchr/testify/require"
)

// swarmTimeout bounds the wait for the fixture swarm's metadata, which would otherwise hold until go test's own
// timeout with no reason given.
const swarmTimeout = time.Minute

func waitForInfo(t *testing.T, to *torrent.Torrent) {
	t.Helper()
	select {
	case <-to.GotInfo():
	case <-time.After(swarmTimeout):
		t.Fatalf("no metadata from the swarm within %s", swarmTimeout)
	}
}

var Cli *torrent.Client

func TestMain(m *testing.M) {
	// a folder of its own, removed after the run: a download left in the shared temp folder
	// would be found by the next run, which then checks it rather than fetching it
	dataDir, err := os.MkdirTemp("", "fs-test-client")
	if err != nil {
		panic(err)
	}
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = dataDir
	cfg.ListenHost = func(string) string { return "127.0.0.1" }
	cfg.ListenPort = 0
	cfg.NoDHT = true
	cfg.NoDefaultPortForwarding = true
	cfg.DisableIPv6 = true
	cfg.DisableUTP = true
	cfg.KeepAliveTimeout = keepAliveInterval

	client, err := torrent.NewClient(cfg)
	if err != nil {
		panic(err)
	}

	Cli = client

	exitVal := m.Run()

	client.Close()
	fixture.close()
	_ = os.RemoveAll(dataDir)

	os.Exit(exitVal)
}

func TestTorrentFilesystem(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test that fetches a torrent from a local swarm in short mode")
	}
	require := require.New(t)

	to := addFixture(t)

	tfs := NewTorrent(600, false)
	tfs.AddTorrent(TorrentWrapper{to})

	files, err := tfs.ReadDir("/")
	require.NoError(err)
	require.Len(files, 1)
	require.Contains(files, fixtureName)

	files, err = tfs.ReadDir("/" + fixtureName)
	require.NoError(err)
	require.Len(files, len(fixtureFiles))

	f, err := tfs.Open("/" + fixtureName + "/not_existing_file.txt")
	require.Equal(os.ErrNotExist, err)
	require.Nil(f)

	firstPath := "/" + fixtureName + "/" + fixtureFiles[0].name
	content := fixtureContent(0)
	f, err = tfs.Open(firstPath)
	require.NoError(err)
	require.NotNil(f)
	require.Equal(f.Size(), int64(len(content)))
	require.False(f.IsDir())

	b := make([]byte, 10)

	n, err := f.Read(b)
	require.NoError(err)
	require.Equal(10, n)
	require.Equal(content[:10], b)

	n, err = f.ReadAt(b, 10)
	require.NoError(err)
	require.Equal(10, n)
	require.Equal(content[10:20], b)

	// a later piece
	n, err = f.ReadAt(b, 40000)
	require.NoError(err)
	require.Equal(10, n)
	require.Equal(content[40000:40010], b)

	// a file that starts part-way into a piece the first one ends in
	last := fixtureContent(len(fixtureFiles) - 1)
	lf, err := tfs.Open("/" + fixtureName + "/" + fixtureFiles[len(fixtureFiles)-1].name)
	require.NoError(err)
	n, err = lf.ReadAt(b, int64(len(last)-10))
	require.NoError(err)
	require.Equal(10, n)
	require.Equal(last[len(last)-10:], b)
	require.NoError(lf.Close())

	// Test Torrent extra methods
	err = tfs.Mkdir("/newdir")
	require.NoError(err)

	err = tfs.Link(firstPath, "/linked.mp3")
	require.NoError(err)

	err = tfs.Rename("/linked.mp3", "/renamed.mp3")
	require.NoError(err)

	err = tfs.Rmdir("/newdir")
	require.NoError(err)

	// Error cases
	require.Error(tfs.Link("/notexists", "/target"))
	require.Error(tfs.Rename("/notexists", "/target"))
	require.Error(tfs.Rmdir("/notexists"))

	err = tfs.Rmdir("/renamed.mp3")
	require.Error(err)

	tfs.RemoveTorrent(to.InfoHash().HexString())
	files, err = tfs.ReadDir("/")
	require.NoError(err)
	require.Len(files, 0)

	require.NoError(f.Close())
}

func TestReadAtTorrent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test that fetches a torrent from a local swarm in short mode")
	}
	require := require.New(t)

	to := addFixture(t)
	torrFile := to.Files()[0]
	content := fixtureContent(0)

	tf := torrentFile{
		readerFunc: torrFile.NewReader,
		len:        torrFile.Length(),
		timeout:    500,
		stats:      &readStats{},
	}
	h := tf.NewHandle()
	defer func() { _ = h.Close() }()

	toRead := make([]byte, 5)
	n, err := h.ReadAt(toRead, 6)
	require.NoError(err)
	require.Equal(5, n)
	require.Equal(content[6:11], toRead)

	n, err = h.ReadAt(toRead, 0)
	require.NoError(err)
	require.Equal(5, n)
	require.Equal(content[:5], toRead)
}

func TestReadAtWrapper(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test that fetches a torrent from a local swarm in short mode")
	}
	t.Parallel()

	require := require.New(t)

	to := addFixture(t)
	torrFile := to.Files()[0]
	content := fixtureContent(0)

	r := newReadAtWrapper(torrFile.NewReader(), 10*time.Second, &readStats{}, zerolog.Nop())
	defer func() { _ = r.Close() }()

	toRead := make([]byte, 5)
	n, err := r.ReadAt(toRead, 6)
	require.NoError(err)
	require.Equal(5, n)
	require.Equal(content[6:11], toRead)

	n, err = r.ReadAt(toRead, 0)
	require.NoError(err)
	require.Equal(5, n)
	require.Equal(content[:5], toRead)

	_ = r.Close()
	n, err = r.ReadAt(toRead, 0)
	require.Equal(0, n)
	require.Equal(io.EOF, err)
}

// TestTorrentFS_ConcurrentAddRemove reproduces removing a torrent while its
// metadata is still arriving: RemoveTorrent used to range fs.s.files without
// storage's own lock while the GotInfo goroutine wrote it concurrently
// (fatal error: concurrent map iteration and map write). It also guards
// against the file resurrecting if metadata arrives after the removal.
func TestTorrentFS_ConcurrentAddRemove(t *testing.T) {
	for i := 0; i < 20; i++ {
		dir := t.TempDir()
		filePath := filepath.Join(dir, fmt.Sprintf("concurrent-%d.txt", i))
		content := []byte(fmt.Sprintf("concurrent add/remove test data %d", i))
		require.NoError(t, os.WriteFile(filePath, content, 0o644))

		info := metainfo.Info{PieceLength: 256 * 1024}
		require.NoError(t, info.BuildFromFilePath(filePath))

		infoBytes, err := bencode.Marshal(info)
		require.NoError(t, err)
		ih := infohash.HashBytes(infoBytes)

		to, _ := Cli.AddTorrentOpt(torrent.AddTorrentOpts{InfoHash: ih})

		tfs := NewTorrent(5, false)
		tfs.AddTorrent(TorrentWrapper{to})

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()
			<-start
			_ = to.SetInfoBytes(infoBytes)
		}()

		go func() {
			defer wg.Done()
			<-start
			tfs.RemoveTorrent(ih.HexString())
		}()

		close(start)
		wg.Wait()

		require.Eventually(t, func() bool {
			files, err := tfs.ReadDir("/")
			return err == nil && len(files) == 0
		}, 2*time.Second, 10*time.Millisecond, "file should not be present regardless of race outcome")

		to.Drop()
	}
}

// multiChunkReader is a minimal missinggo.ReadContexter returning one
// pre-set chunk per call, then io.EOF.
type multiChunkReader struct {
	chunks [][]byte
	i      int
}

func (m *multiChunkReader) ReadContext(ctx context.Context, p []byte) (int, error) {
	if m.i >= len(m.chunks) {
		return 0, io.EOF
	}
	n := copy(p, m.chunks[m.i])
	m.i++
	return n, nil
}

func TestReadAtLeast(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	// test short buffer error
	n, err := readAtLeast(nil, make([]byte, 1), 2, nil)
	require.Equal(0, n)
	require.ErrorIs(err, io.ErrShortBuffer)
}

// TestReadAtLeast_ReportsProgressAndAccumulates guards readAtLeast's basic
// contract: keep calling ReadContext until min bytes are gathered,
// signalling prog (non-blockingly) after every partial read.
//
// This replaces a previous test (TestReadAtLeast_PooledTimerNotStolen) that
// guarded a race in a since-removed pooled *time.Timer shared between
// readAtLeast's own per-iteration watchdog goroutine and its caller (see
// BACKLOG.md, "Pooled timer released before its watchdog stops", and commit
// a10f063). That whole mechanism — a per-iteration timeout inside
// readAtLeast, with a watchdog goroutine racing a caller over a pooled
// timer — no longer exists: timeout enforcement moved entirely to
// readAtWrapper.doRead, which owns its own timers and never shares one
// across goroutines, so the bug class that test guarded (a stale watchdog
// reading from a timer a new caller had already Reset()) is now
// structurally impossible rather than merely fixed.
func TestReadAtLeast_ReportsProgressAndAccumulates(t *testing.T) {
	multi := &multiChunkReader{chunks: [][]byte{[]byte("ab"), []byte("cd"), []byte("ef")}}
	buf := make([]byte, 6)
	prog := make(chan struct{}, 1)

	n, err := readAtLeast(multi, buf, 6, prog)
	require.NoError(t, err)
	require.Equal(t, 6, n)
	require.Equal(t, "abcdef", string(buf))

	select {
	case <-prog:
	default:
		t.Fatal("expected at least one non-blocking progress signal")
	}
}

// raceFakeReader is a minimal `reader` (internal/fs/torrent.go) fake used to
// exercise torrentFileHandle's locking, independent of a real torrent.Reader.
type raceFakeReader struct {
	mu     sync.Mutex
	closed bool
}

func (f *raceFakeReader) readLocked(p []byte) (int, error) {
	time.Sleep(time.Millisecond) // widen the window for a concurrent Close
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func (f *raceFakeReader) Read(p []byte) (int, error)              { return f.readLocked(p) }
func (f *raceFakeReader) ReadAt(p []byte, off int64) (int, error) { return f.readLocked(p) }
func (f *raceFakeReader) abandoned() bool                         { return false }
func (f *raceFakeReader) readFrom(p []byte, _ int64) (int, error) { return f.readLocked(p) }

func (f *raceFakeReader) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// TestTorrentFileHandle_ReadCloseRace guards against a previously-fixed bug:
// Read/ReadAt used to re-read h.reader from the struct after load() released
// h.mu, rather than using the value load() returned. A concurrent Close()
// could nil h.reader in between, so the nil-check would pass but the field
// read moments later for the actual call would see nil, panicking on a
// nil-interface method call. Read/ReadAt now capture load()'s return value
// once and never touch h.reader again, so a race here should only ever
// surface as the harmless io.ErrClosedPipe from raceFakeReader, never a
// panic — this test's only real assertion is "runs clean under -race".
func TestTorrentFileHandle_ReadCloseRace(t *testing.T) {
	for i := 0; i < 200; i++ {
		h := &torrentFileHandle{
			torrentFile: &torrentFile{timeout: 5, stats: &readStats{}, log: zerolog.Nop()},
			reader:      &raceFakeReader{},
		}

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			buf := make([]byte, 4)
			_, _ = h.Read(buf)
		}()
		go func() {
			defer wg.Done()
			buf := make([]byte, 4)
			_, _ = h.ReadAt(buf, 0)
		}()
		go func() {
			defer wg.Done()
			_ = h.Close()
		}()
		wg.Wait()
	}
}

// fakeTorrentReader is a minimal torrent.Reader implementation for testing
// load()'s readahead configuration without a real torrent.
type fakeTorrentReader struct {
	readaheadSet  int64
	responsiveSet bool
}

func (f *fakeTorrentReader) SetContext(ctx context.Context) {}
func (f *fakeTorrentReader) Read(p []byte) (int, error)     { return 0, io.EOF }

func (f *fakeTorrentReader) Seek(offset int64, whence int) (int64, error)           { return 0, nil }
func (f *fakeTorrentReader) Close() error                                           { return nil }
func (f *fakeTorrentReader) ReadContext(ctx context.Context, p []byte) (int, error) { return 0, io.EOF }

func (f *fakeTorrentReader) SetReadahead(a int64)                      { f.readaheadSet = a }
func (f *fakeTorrentReader) SetReadaheadFunc(fn torrent.ReadaheadFunc) {}
func (f *fakeTorrentReader) SetResponsive()                            { f.responsiveSet = true }

// TestTorrentFileHandle_Load_SetsReadahead is the regression test for the
// slow-stream-start fix: a freshly opened torrent.Reader must get a static
// readahead window, since the library's default readahead function starts
// at zero on every fresh Open/Seek and only grows as a read continues
// contiguously.
func TestTorrentFileHandle_Load_SetsReadahead(t *testing.T) {
	fake := &fakeTorrentReader{}
	h := &torrentFileHandle{
		torrentFile: &torrentFile{
			timeout:    5,
			stats:      &readStats{},
			log:        zerolog.Nop(),
			readerFunc: func() torrent.Reader { return fake },
		},
	}

	r := h.load()
	require.NotNil(t, r)
	require.Equal(t, int64(minReadahead), fake.readaheadSet)
	require.False(t, fake.responsiveSet, "responsive must default off")

	// A second load() call must reuse the existing reader, not create (and
	// configure) a new one.
	fake.readaheadSet = 0
	r2 := h.load()
	require.Same(t, r, r2)
	require.Zero(t, fake.readaheadSet)
}

// stubTorrentReader is a configurable torrent.Reader fake for exercising
// readAtWrapper's stuck-read handling without a real torrent or network.
// Its ReadContext deliberately does not select on ctx.Done() while blocked:
// that's what reproduces "underlying reader that never honours
// cancellation and never returns" — the exact anacrolix/torrent v1.61.0
// behavior (see readAtWrapper's doc comment in torrent.go) that motivated
// this whole redesign.
type stubTorrentReader struct {
	block chan struct{} // if non-nil, ReadContext blocks here until closed
	data  []byte        // bytes copied into p once unblocked (or immediately if block == nil)

	reads    atomic.Int64
	closes   atomic.Int64
	inFlight atomic.Int64 // ReadContext calls not yet returned
}

// waitForReads waits until n reads are inside the stub.
func (s *stubTorrentReader) waitForReads(t *testing.T, n int64) {
	t.Helper()
	require.Eventually(t, func() bool { return s.inFlight.Load() == n }, 5*time.Second, time.Millisecond)
}

func (s *stubTorrentReader) SetContext(context.Context)                {}
func (s *stubTorrentReader) SetReadahead(int64)                        {}
func (s *stubTorrentReader) SetReadaheadFunc(f torrent.ReadaheadFunc)  {}
func (s *stubTorrentReader) SetResponsive()                            {}
func (s *stubTorrentReader) Seek(off int64, whence int) (int64, error) { return off, nil }
func (s *stubTorrentReader) Close() error                              { s.closes.Add(1); return nil }

func (s *stubTorrentReader) Read(p []byte) (int, error) {
	return s.ReadContext(context.Background(), p)
}

func (s *stubTorrentReader) ReadContext(ctx context.Context, p []byte) (int, error) {
	s.reads.Add(1)
	s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	if s.block != nil {
		<-s.block
	}
	return copy(p, s.data), nil
}

// trickleTorrentReader returns 1 byte per ReadContext call after a fixed
// delay, to exercise readAtWrapper's per-progress deadline reset: a single
// read can legitimately take longer than one wrapper timeout, provided it
// keeps making forward progress within each window.
type trickleTorrentReader struct {
	delay  time.Duration
	remain int
}

func (t *trickleTorrentReader) SetContext(context.Context)                {}
func (t *trickleTorrentReader) SetReadahead(int64)                        {}
func (t *trickleTorrentReader) SetReadaheadFunc(torrent.ReadaheadFunc)    {}
func (t *trickleTorrentReader) SetResponsive()                            {}
func (t *trickleTorrentReader) Seek(off int64, whence int) (int64, error) { return off, nil }
func (t *trickleTorrentReader) Close() error                              { return nil }
func (t *trickleTorrentReader) Read(p []byte) (int, error) {
	return t.ReadContext(context.Background(), p)
}

func (t *trickleTorrentReader) ReadContext(ctx context.Context, p []byte) (int, error) {
	if t.remain <= 0 {
		return 0, io.EOF
	}
	time.Sleep(t.delay)
	t.remain--
	p[0] = 'x'
	return 1, nil
}

// TestReadAtWrapper_StuckRead_ReturnsWithinDeadline is the core regression
// test for the OOM fix: a read whose underlying torrent.Reader never
// returns (and never honours context cancellation — see stubTorrentReader)
// must still surface an error within its configured deadline, instead of
// blocking forever while its goroutine's stack grows without bound.
func TestReadAtWrapper_StuckRead_ReturnsWithinDeadline(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	stub := &stubTorrentReader{block: block, data: []byte{0, 0, 0, 0}}

	timeout := 100 * time.Millisecond
	r := newReadAtWrapper(stub, timeout, &readStats{}, zerolog.Nop())

	start := time.Now()
	n, err := r.ReadAt(make([]byte, 4), 0)
	elapsed := time.Since(start)

	require.Equal(t, 0, n)
	require.ErrorIs(t, err, ErrReadTimeout)
	require.GreaterOrEqual(t, elapsed, timeout)
	require.Less(t, elapsed, 3*timeout)
	require.True(t, r.(*readAtWrapper).abandoned())
}

// TestReadAtWrapper_DoesNotWriteCallerBufferAfterTimeout is the test that
// justifies doRead's scratch buffer: the abandoned worker keeps writing
// into whatever buffer it was given long after ReadAt has returned. If that
// were the caller's own p (e.g. a FUSE kernel read buffer that gets
// recycled for an unrelated file the instant this call returns), the result
// would be memory corruption and cross-file data disclosure, not just a
// stale value.
func TestReadAtWrapper_DoesNotWriteCallerBufferAfterTimeout(t *testing.T) {
	block := make(chan struct{})
	stub := &stubTorrentReader{block: block, data: []byte{0xFF, 0xFF, 0xFF, 0xFF}}

	timeout := 80 * time.Millisecond
	r := newReadAtWrapper(stub, timeout, &readStats{}, zerolog.Nop())

	p := make([]byte, 4)
	for i := range p {
		p[i] = 0xAA
	}

	n, err := r.ReadAt(p, 0)
	require.Equal(t, 0, n)
	require.ErrorIs(t, err, ErrReadTimeout)
	require.Equal(t, []byte{0xAA, 0xAA, 0xAA, 0xAA}, p, "caller buffer must be untouched by a timed-out read")

	close(block) // let the abandoned worker finally proceed
	require.Eventually(t, func() bool { return stub.closes.Load() == 1 }, time.Second, 5*time.Millisecond)

	require.Equal(t, []byte{0xAA, 0xAA, 0xAA, 0xAA}, p, "caller buffer must stay untouched even after the abandoned worker finally completes")
}

// TestReadAtWrapper_SubsequentReadReturnsPoisonedAfterAbandon proves a dead
// wrapper fails fast rather than waiting out another full deadline — the
// second read must not wedge behind the first read's abandoned goroutine.
func TestReadAtWrapper_SubsequentReadReturnsPoisonedAfterAbandon(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	stub := &stubTorrentReader{block: block, data: []byte{0, 0, 0, 0}}

	r := newReadAtWrapper(stub, 50*time.Millisecond, &readStats{}, zerolog.Nop())

	_, err := r.ReadAt(make([]byte, 4), 0)
	require.ErrorIs(t, err, ErrReadTimeout)

	start := time.Now()
	n, err := r.ReadAt(make([]byte, 4), 0)
	elapsed := time.Since(start)
	require.Equal(t, 0, n)
	require.ErrorIs(t, err, errReaderAbandoned)
	require.Less(t, elapsed, 20*time.Millisecond, "a poisoned wrapper must fail fast, not wait out another deadline")
}

// TestReadAtWrapper_QueuedReadReleasedWhenHolderAbandons is the cascade
// regression test: a second read queued behind a stuck one must be released
// promptly when the holder abandons, not wedged for its own separate full
// deadline counted from when it queued.
func TestReadAtWrapper_QueuedReadReleasedWhenHolderAbandons(t *testing.T) {
	synctest.Test(t, testQueuedReadReleasedWhenHolderAbandons)
}

func testQueuedReadReleasedWhenHolderAbandons(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	stub := &stubTorrentReader{block: block, data: []byte{0, 0, 0, 0}}

	timeout := 400 * time.Millisecond
	r := newReadAtWrapper(stub, timeout, &readStats{}, zerolog.Nop())

	go func() { _, _ = r.ReadAt(make([]byte, 4), 0) }()
	time.Sleep(100 * time.Millisecond) // let read #1 grab sem well before read #2 starts

	start := time.Now()
	n, err := r.ReadAt(make([]byte, 4), 8)
	elapsed := time.Since(start)

	require.Equal(t, 0, n)
	require.ErrorIs(t, err, errReaderAbandoned)
	require.Less(t, elapsed, timeout, "queued read must be released by the holder's abandonment, not wait out its own separate deadline")
}

// TestReadAtWrapper_CloseDuringStuckRead confirms Close is bounded by the
// in-flight read's own deadline (never longer, since every read
// self-terminates) and never touches the underlying reader while a
// goroutine might still be inside it.
func TestReadAtWrapper_CloseDuringStuckRead(t *testing.T) {
	block := make(chan struct{})
	stub := &stubTorrentReader{block: block, data: []byte{0, 0, 0, 0}}

	timeout := 150 * time.Millisecond
	r := newReadAtWrapper(stub, timeout, &readStats{}, zerolog.Nop())

	go func() { _, _ = r.ReadAt(make([]byte, 4), 0) }()
	stub.waitForReads(t, 1)

	start := time.Now()
	err := r.Close()
	elapsed := time.Since(start)

	require.NoError(t, err)
	require.Less(t, elapsed, 2*timeout, "Close must be bounded by the stuck read's own deadline")
	require.Equal(t, int64(0), stub.closes.Load(), "must not close a reader a goroutine is still inside")

	close(block)
	require.Eventually(t, func() bool { return stub.closes.Load() == 1 }, time.Second, 5*time.Millisecond)
}

// TestReadAtWrapper_CloseDuringNormalRead preserves the pre-redesign
// contract: Close waits out a genuinely in-flight (non-stuck) read, then
// closes the underlying reader exactly once.
func TestReadAtWrapper_CloseDuringNormalRead(t *testing.T) {
	release := make(chan struct{})
	stub := &stubTorrentReader{block: release, data: []byte("DATA")}
	r := newReadAtWrapper(stub, time.Second, &readStats{}, zerolog.Nop())

	type readOutcome struct {
		n   int
		err error
	}
	readCh := make(chan readOutcome, 1)
	go func() {
		n, err := r.ReadAt(make([]byte, 4), 0)
		readCh <- readOutcome{n, err}
	}()
	stub.waitForReads(t, 1)

	closeErrCh := make(chan error, 1)
	go func() {
		closeErrCh <- r.Close()
	}()
	require.Eventually(t, r.(*readAtWrapper).closedFlag.Load, 5*time.Second, time.Millisecond)

	close(release)

	ro := <-readCh
	require.NoError(t, ro.err)
	require.Equal(t, 4, ro.n)
	require.NoError(t, <-closeErrCh)
	require.Equal(t, int64(1), stub.closes.Load())
}

// TestReadAtWrapper_ProgressExtendsDeadline guards against regressing
// legitimately slow reads on a thin swarm: the deadline resets on every
// partial read, so a call can take longer in total than one timeout window
// provided it never goes a full window without making progress.
func TestReadAtWrapper_ProgressExtendsDeadline(t *testing.T) {
	// Each gap must sit well inside the deadline and the whole read well past it. A 60ms
	// gap against 100ms left too little room for a busy CI runner's timer slop (macOS
	// failed it); 50ms against 250ms leaves 200ms, and the 500ms read still takes twice
	// the deadline, so it only passes if progress extends it.
	trickle := &trickleTorrentReader{delay: 50 * time.Millisecond, remain: 10}
	timeout := 250 * time.Millisecond

	r := newReadAtWrapper(trickle, timeout, &readStats{}, zerolog.Nop())

	n, err := r.ReadAt(make([]byte, 10), 0)
	require.NoError(t, err)
	require.Equal(t, 10, n)
}

// TestTorrentFileHandle_RecoversAfterAbandonedRead is goal 3's regression
// test: after a read is abandoned, the handle must recover on its own —
// discarding the dead reader and building a fresh one — rather than staying
// wedged for the life of the handle.
func TestTorrentFileHandle_RecoversAfterAbandonedRead(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	stuckStub := &stubTorrentReader{block: block, data: []byte{0, 0, 0, 0}}
	workingStub := &stubTorrentReader{data: []byte("GOOD")}

	var calls atomic.Int64
	h := &torrentFileHandle{
		torrentFile: &torrentFile{
			timeout: 1, // seconds — torrentFile.timeout's smallest practical unit
			stats:   &readStats{},
			log:     zerolog.Nop(),
			readerFunc: func() torrent.Reader {
				if calls.Add(1) == 1 {
					return stuckStub
				}
				return workingStub
			},
		},
	}

	buf := make([]byte, 4)
	n, err := h.ReadAt(buf, 0)
	require.Equal(t, 0, n)
	require.ErrorIs(t, err, ErrReadTimeout)
	require.Equal(t, int64(0), stuckStub.closes.Load(), "must not close a reader that still has a goroutine inside it")

	n, err = h.ReadAt(buf, 0)
	require.NoError(t, err)
	require.Equal(t, 4, n)
	require.Equal(t, "GOOD", string(buf))
	require.Equal(t, int64(2), calls.Load(), "readerFunc must be called again to build the fresh reader")
}

// TestTorrentFileHandle_ReadAtRetriesOnReaderPoisonedConcurrently covers the
// case Read/ReadAt's single-retry exists for: a reader poisoned by a
// *different* concurrent caller sharing the same handle, not just a caller
// retrying after its own previous call.
func TestTorrentFileHandle_ReadAtRetriesOnReaderPoisonedConcurrently(t *testing.T) {
	synctest.Test(t, testReadAtRetriesOnReaderPoisonedConcurrently)
}

func testReadAtRetriesOnReaderPoisonedConcurrently(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	stuckStub := &stubTorrentReader{block: block, data: []byte{0, 0, 0, 0}}
	workingStub := &stubTorrentReader{data: []byte("GOOD")}

	var calls atomic.Int64
	h := &torrentFileHandle{
		torrentFile: &torrentFile{
			timeout: 1,
			stats:   &readStats{},
			log:     zerolog.Nop(),
			readerFunc: func() torrent.Reader {
				if calls.Add(1) == 1 {
					return stuckStub
				}
				return workingStub
			},
		},
	}

	// Both goroutines below share this same, soon-to-be-poisoned reader.
	_ = h.load()

	var wg sync.WaitGroup
	wg.Add(2)
	var err1, err2 error
	var n2 int
	go func() {
		defer wg.Done()
		_, err1 = h.ReadAt(make([]byte, 4), 0) // occupies sem, abandons at its deadline
	}()
	// The second read waits for sem for up to the same 1s timeout, so it starts well after the
	// first, whose deadline poisons the reader before the second's is up.
	time.Sleep(500 * time.Millisecond)
	go func() {
		defer wg.Done()
		buf := make([]byte, 4)
		n2, err2 = h.ReadAt(buf, 8) // queued behind the dying reader; must recover
	}()
	wg.Wait()

	require.ErrorIs(t, err1, ErrReadTimeout)
	require.NoError(t, err2)
	require.Equal(t, 4, n2)
}

// TestTorrentFile_StuckHandleDoesNotAffectOtherHandles: each Open()/NewHandle
// gets its own reader (see ContainerFs.Open's doc comment), so a stuck read
// on one handle must never affect reads on another handle of the same file.
func TestTorrentFile_StuckHandleDoesNotAffectOtherHandles(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })

	stuck := &stubTorrentReader{block: block, data: []byte{0, 0, 0, 0}}
	var calls atomic.Int64
	tf := &torrentFile{
		timeout: 1,
		stats:   &readStats{},
		log:     zerolog.Nop(),
		readerFunc: func() torrent.Reader {
			if calls.Add(1) == 1 {
				return stuck
			}
			return &stubTorrentReader{data: []byte("OK")}
		},
	}

	h1 := tf.NewHandle()
	h2 := tf.NewHandle()

	go func() { _, _ = h1.ReadAt(make([]byte, 4), 0) }()
	stuck.waitForReads(t, 1)

	buf := make([]byte, 2)
	n, err := h2.ReadAt(buf, 0)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, "OK", string(buf))
}

// TestReadAtWrapper_AbandonedGoroutinesAreBounded is the direct regression
// test for the OOM mechanism itself: N abandoned reads must leak roughly N
// parked goroutines (one worker each), not a runaway multiple, and they
// must all exit once their underlying read finally (or never — here,
// deliberately) returns.
func TestReadAtWrapper_AbandonedGoroutinesAreBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("goroutine-count test is slow")
	}
	const n = 25
	block := make(chan struct{})
	// One stub shared by every wrapper counts the worker goroutines parked in it.
	// runtime.NumGoroutine can't: earlier tests' workers, released by their cleanups,
	// may still be exiting and pull the count down while this test runs.
	stub := &stubTorrentReader{block: block, data: []byte{0, 0, 0, 0}}

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := newReadAtWrapper(stub, 60*time.Millisecond, &readStats{}, zerolog.Nop())
			_, _ = r.ReadAt(make([]byte, 4), 0)
		}()
	}
	wg.Wait() // every read above has abandoned by now

	// A worker may abandon before it's even been scheduled, so wait for each to reach the stub.
	require.Eventually(t, func() bool {
		return stub.inFlight.Load() == n
	}, 2*time.Second, 10*time.Millisecond, "each abandoned read should leave exactly its worker goroutine parked")

	close(block) // release all n stuck goroutines

	require.Eventually(t, func() bool {
		return stub.inFlight.Load() == 0
	}, 2*time.Second, 10*time.Millisecond, "abandoned goroutines must exit once their read finally returns")
}

// TestTorrentFileHandle_FirstRead_FiresOnce guards the OnFirstRead hook
// added for cold-start timing instrumentation (internal/torrent.Timings):
// it must fire exactly once per file, regardless of how many handles are
// opened or how many reads happen, with the duration measured from the
// specific handle that produced the first byte.
func TestTorrentFileHandle_FirstRead_FiresOnce(t *testing.T) {
	type call struct {
		hash, path string
		sinceOpen  time.Duration
	}
	calls := make(chan call, 10)

	tf := &torrentFile{
		hash:    "deadbeef",
		path:    "/movie.mkv",
		timeout: 5,
		stats:   &readStats{},
		log:     zerolog.Nop(),
		readerFunc: func() torrent.Reader {
			return &stubTorrentReader{data: []byte{1, 2, 3, 4}}
		},
		onFirstRead: func(hash, path string, sinceOpen time.Duration) {
			calls <- call{hash, path, sinceOpen}
		},
	}

	h1 := tf.NewHandle()
	time.Sleep(5 * time.Millisecond) // give sinceOpen something non-zero to measure
	n, err := h1.ReadAt(make([]byte, 4), 0)
	require.NoError(t, err)
	require.Equal(t, 4, n)

	h2 := tf.NewHandle()
	_, err = h2.ReadAt(make([]byte, 4), 0)
	require.NoError(t, err)

	select {
	case c := <-calls:
		require.Equal(t, "deadbeef", c.hash)
		require.Equal(t, "/movie.mkv", c.path)
		require.GreaterOrEqual(t, c.sinceOpen, 5*time.Millisecond)
	case <-time.After(time.Second):
		t.Fatal("onFirstRead was never called")
	}

	select {
	case c := <-calls:
		t.Fatalf("onFirstRead fired a second time: %+v", c)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestTorrentFileHandle_FirstRead_NotFiredOnTimeout confirms the hook only
// reports a genuine first byte, not a call that returned zero bytes because
// it hit its deadline.
func TestTorrentFileHandle_FirstRead_NotFiredOnTimeout(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })

	fired := false
	tf := &torrentFile{
		hash:    "h",
		path:    "/p",
		timeout: 1,
		stats:   &readStats{},
		log:     zerolog.Nop(),
		readerFunc: func() torrent.Reader {
			return &stubTorrentReader{block: block, data: []byte{0, 0, 0, 0}}
		},
		onFirstRead: func(hash, path string, sinceOpen time.Duration) { fired = true },
	}

	h := tf.NewHandle()
	n, err := h.ReadAt(make([]byte, 4), 0)
	require.Equal(t, 0, n)
	require.ErrorIs(t, err, ErrReadTimeout)
	require.False(t, fired, "a timed-out read must not be reported as a first byte")
}

// TestTorrentFileHandle_FirstRead_NilSafeWhenUnset confirms a file with no
// OnFirstRead registered (the default — Service only sets one via
// TorrentFS.OnFirstRead) reads normally with no nil-func-call panic.
func TestTorrentFileHandle_FirstRead_NilSafeWhenUnset(t *testing.T) {
	tf := &torrentFile{
		hash:    "h",
		path:    "/p",
		timeout: 5,
		stats:   &readStats{},
		log:     zerolog.Nop(),
		readerFunc: func() torrent.Reader {
			return &stubTorrentReader{data: []byte{1, 2, 3, 4}}
		},
	}
	h := tf.NewHandle()
	n, err := h.ReadAt(make([]byte, 4), 0)
	require.NoError(t, err)
	require.Equal(t, 4, n)
}

// TestTorrentFileHandle_ReadStart: OnReadStart fires when a handle starts reading, once
// per reader rather than per read, and again for the next handle.
func TestTorrentFileHandle_ReadStart(t *testing.T) {
	var starts []string
	tf := &torrentFile{
		hash:    "h",
		path:    "/p",
		timeout: 5,
		stats:   &readStats{},
		log:     zerolog.Nop(),
		readerFunc: func() torrent.Reader {
			return &stubTorrentReader{data: []byte{1, 2, 3, 4}}
		},
		onReadStart: func(hash string) { starts = append(starts, hash) },
	}
	h := tf.NewHandle()
	require.Empty(t, starts, "opening isn't reading")
	for range 3 {
		_, err := h.ReadAt(make([]byte, 4), 0)
		require.NoError(t, err)
	}
	require.Equal(t, []string{"h"}, starts)

	_, err := tf.NewHandle().ReadAt(make([]byte, 4), 0)
	require.NoError(t, err)
	require.Equal(t, []string{"h", "h"}, starts)
}

// BenchmarkReadAtWrapper_ReadAt_Cached isolates readAtWrapper's own overhead
// (goroutine spawn, channel handoff, scratch-buffer copy) from real I/O, by
// serving every read from memory in a single ReadContext call. Compare
// before/after any change here with benchstat per docs/content/docs/benchmarking.md.
func BenchmarkReadAtWrapper_ReadAt_Cached(b *testing.B) {
	data := make([]byte, 128*1024)
	stub := &stubTorrentReader{data: data}
	r := newReadAtWrapper(stub, 30*time.Second, &readStats{}, zerolog.Nop())
	defer func() { _ = r.Close() }()

	buf := make([]byte, len(data))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := r.ReadAt(buf, 0); err != nil {
			b.Fatal(err)
		}
	}
}

// TestTorrentFS_RemoveBeforeMetadataStopsWaiting guards against a goroutine leak: a
// torrent waiting for metadata that never arrives (a dead magnet) kept a goroutine
// blocked on GotInfo forever after it was removed.
func TestTorrentFS_RemoveBeforeMetadataStopsWaiting(t *testing.T) {
	ih := infohash.HashBytes([]byte("metadata that never arrives"))
	to, _ := Cli.AddTorrentOpt(torrent.AddTorrentOpts{InfoHash: ih})
	defer to.Drop()

	waiters := func() int {
		buf := make([]byte, 1<<20)
		return strings.Count(string(buf[:runtime.Stack(buf, true)]), "(*TorrentFS).AddTorrent.func")
	}

	tfs := NewTorrent(5, false)
	tfs.AddTorrent(TorrentWrapper{to})
	require.Eventually(t, func() bool { return waiters() == 1 }, time.Second, 10*time.Millisecond)

	tfs.RemoveTorrent(ih.HexString())
	require.Eventually(t, func() bool { return waiters() == 0 }, time.Second, 10*time.Millisecond,
		"the goroutine waiting for metadata should stop once the torrent is removed")
}

// seekingTorrentReader serves data from a position Seek sets. With stallAfter set, every
// read once that many reads have run blocks until stall is closed.
type seekingTorrentReader struct {
	*bytes.Reader
	stall      chan struct{}
	stallAfter int64
	reads      atomic.Int64
}

func (s *seekingTorrentReader) SetContext(context.Context)             {}
func (s *seekingTorrentReader) SetReadahead(int64)                     {}
func (s *seekingTorrentReader) SetReadaheadFunc(torrent.ReadaheadFunc) {}
func (s *seekingTorrentReader) SetResponsive()                         {}
func (s *seekingTorrentReader) Close() error                           { return nil }

func (s *seekingTorrentReader) ReadContext(_ context.Context, p []byte) (int, error) {
	if s.stall != nil && s.reads.Add(1) > s.stallAfter {
		<-s.stall
	}
	return s.Read(p)
}

// TestReadAtWrapper_ReadAtPastTheEndIsEOF: a ReadAt that runs off the end of the file
// returns what's there with io.EOF, not io.ErrUnexpectedEOF.
func TestReadAtWrapper_ReadAtPastTheEndIsEOF(t *testing.T) {
	r := newReadAtWrapper(&seekingTorrentReader{Reader: bytes.NewReader([]byte("0123456789"))},
		time.Second, &readStats{}, zerolog.Nop())

	buf := make([]byte, 8)
	n, err := r.ReadAt(buf, 6)
	require.Equal(t, 4, n)
	require.ErrorIs(t, err, io.EOF)
	require.NotErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Equal(t, "6789", string(buf[:n]))
}

// TestTorrentFileHandle_ReadResumesAfterAbandonedRead: once a stuck read has been
// abandoned, the next Read carries on where the file was, rather than starting again at
// the beginning with the fresh reader that replaces it.
func TestTorrentFileHandle_ReadResumesAfterAbandonedRead(t *testing.T) {
	data := []byte("01234567")
	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })

	var calls atomic.Int64
	h := &torrentFileHandle{
		torrentFile: &torrentFile{
			timeout: 1,
			stats:   &readStats{},
			log:     zerolog.Nop(),
			readerFunc: func() torrent.Reader {
				if calls.Add(1) == 1 {
					return &seekingTorrentReader{Reader: bytes.NewReader(data), stall: stall, stallAfter: 1}
				}
				return &seekingTorrentReader{Reader: bytes.NewReader(data)}
			},
		},
	}

	buf := make([]byte, 4)
	n, err := h.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "0123", string(buf[:n]))

	_, err = h.Read(buf)
	require.ErrorIs(t, err, ErrReadTimeout)

	n, err = h.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "4567", string(buf[:n]))

	// ReadAt doesn't move the position Read uses
	_, err = h.ReadAt(buf, 0)
	require.NoError(t, err)
	_, err = h.Read(buf)
	require.ErrorIs(t, err, io.EOF)
}

// TestReadAtWrapper_LocalReadRunsOnTheCaller: a read local can do runs inline, so it isn't
// abandoned on the deadline; one it can't do goes to the reader, deadline and all.
func TestReadAtWrapper_LocalReadRunsOnTheCaller(t *testing.T) {
	for _, local := range []bool{true, false} {
		t.Run(fmt.Sprintf("local=%v", local), func(t *testing.T) {
			block := make(chan struct{})
			stub := &stubTorrentReader{block: block, data: []byte("abcd")}
			r := newReadAtWrapper(stub, 50*time.Millisecond, &readStats{}, zerolog.Nop())
			r.(*readAtWrapper).local = fakeLocal(func(p []byte, _ int64) (int, bool, error) {
				if !local {
					return 0, false, nil
				}
				<-block
				return copy(p, "abcd"), true, nil
			})
			time.AfterFunc(150*time.Millisecond, func() { close(block) })

			p := make([]byte, 4)
			n, err := r.ReadAt(p, 0)
			if local {
				require.NoError(t, err)
				require.Equal(t, "abcd", string(p[:n]))
				require.Zero(t, stub.reads.Load(), "a local read doesn't touch the reader")
				return
			}
			require.ErrorIs(t, err, ErrReadTimeout)
		})
	}
}

// TestReadAtWrapper_LocalReadCountsInFlight: a torrent is dropped only once no read is in it
// (inflight.go), and a local one is.
func TestReadAtWrapper_LocalReadCountsInFlight(t *testing.T) {
	block := make(chan struct{})
	r := newReadAtWrapper(&stubTorrentReader{}, time.Second, &readStats{}, zerolog.Nop())
	rw := r.(*readAtWrapper)
	rw.hash = "local-inflight"
	rw.local = fakeLocal(func(p []byte, _ int64) (int, bool, error) {
		<-block
		return len(p), true, nil
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = r.ReadAt(make([]byte, 4), 0)
	}()
	require.Eventually(t, func() bool { return LibraryReadsInFlight("local-inflight") == 1 }, time.Second, time.Millisecond)
	close(block)
	<-done
	require.Equal(t, 0, LibraryReadsInFlight("local-inflight"))
}

// TestPieceSync_ReadLocal reads a downloaded file straight from storage: each range as the
// reader returns it, and the end of the file as io.EOF.
func TestPieceSync_ReadLocal(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test that fetches a torrent from a local swarm in short mode")
	}
	to := addFixture(t)
	f := to.Files()[0]
	content := fixtureContent(0)
	s := newPieceSync(f)
	require.NotNil(t, s)
	l := s.newLocalReader()
	defer l.close()

	// download it all first
	r := f.NewReader()
	got := make([]byte, len(content))
	_, err := io.ReadFull(r, got)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Equal(t, content, got)

	for _, off := range []int64{0, 1, int64(len(content)) / 2} {
		p := make([]byte, 5)
		n, ok, err := l.read(p, off)
		require.True(t, ok)
		require.NoError(t, err)
		require.Equal(t, content[off:off+5], p[:n])
	}

	p := make([]byte, 8)
	n, ok, err := l.read(p, int64(len(content))-3)
	require.True(t, ok)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, content[len(content)-3:], p[:n])

	_, ok, err = l.read(p, int64(len(content)))
	require.True(t, ok)
	require.ErrorIs(t, err, io.EOF)
}

type fakeLocal func(p []byte, off int64) (int, bool, error)

func (f fakeLocal) read(p []byte, off int64) (int, bool, error) { return f(p, off) }
func (fakeLocal) close()                                        {}

// TestReadAtWrapper_ConcurrentReadsGetTheirOwnData: the kernel sends several reads on one handle
// at once. Each must get its own bytes; one released its hold on the scratch buffer before
// copying out of it, so the next read could overwrite what it returned.
func TestReadAtWrapper_ConcurrentReadsGetTheirOwnData(t *testing.T) {
	content := make([]byte, 1<<20)
	for i := range content {
		content[i] = byte(i * 31 / 7)
	}
	r := newReadAtWrapper(&seekingTorrentReader{Reader: bytes.NewReader(content)}, time.Second, &readStats{}, zerolog.Nop())

	const chunk = 4 << 10
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := make([]byte, chunk)
			for i := range 200 {
				off := int64((g*200+i)*chunk) % int64(len(content)-chunk)
				n, err := r.ReadAt(p, off)
				if err != nil || !bytes.Equal(p[:n], content[off:off+chunk]) {
					t.Errorf("read at %d: got other bytes (err %v)", off, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// TestTorrentFileHandle_DataEndingEarlyIsntEOF: io.EOF tells FUSE the file ended, so data that
// stops short of the file's length must be an error instead.
func TestTorrentFileHandle_DataEndingEarlyIsntEOF(t *testing.T) {
	tf := &torrentFile{
		readerFunc: func() torrent.Reader { return &seekingTorrentReader{Reader: bytes.NewReader([]byte("0123"))} },
		len:        8,
		timeout:    5,
		stats:      &readStats{},
		log:        zerolog.Nop(),
	}
	h := tf.NewHandle()
	defer func() { _ = h.Close() }()

	n, err := h.ReadAt(make([]byte, 8), 0)
	require.Equal(t, 4, n)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)

	tf.len = 4
	h2 := tf.NewHandle()
	defer func() { _ = h2.Close() }()
	n, err = h2.ReadAt(make([]byte, 8), 2)
	require.Equal(t, 2, n)
	require.ErrorIs(t, err, io.EOF, "the end of the file is still io.EOF")
}

// TestReadAtWrapper_SlowNetworkReadsArentWarnings: waiting for a piece to download is how a read
// ahead of the download goes, once per piece, so only a slow read of data on disk warns.
func TestReadAtWrapper_SlowNetworkReadsArentWarnings(t *testing.T) {
	var buf bytes.Buffer
	rw := newReadAtWrapper(&stubTorrentReader{}, time.Second, &readStats{}, zerolog.New(&buf)).(*readAtWrapper)

	rw.logSlow(0, 1, slowRead, false)
	require.Contains(t, buf.String(), `"level":"debug"`)
	buf.Reset()
	rw.logSlow(0, 1, slowRead, true)
	require.Contains(t, buf.String(), `"level":"warn"`)
	buf.Reset()
	rw.logSlow(0, 1, slowRead-time.Millisecond, true)
	require.Empty(t, buf.String())
}

// A reader asks for a piece ahead of where it reads, from minReadahead to maxReadahead.
func TestReadaheadFor(t *testing.T) {
	require.Equal(t, int64(minReadahead), readaheadFor(256*1024))
	require.Equal(t, int64(16*1024*1024), readaheadFor(16*1024*1024))
	require.Equal(t, int64(maxReadahead), readaheadFor(128*1024*1024))
}

// With probe readahead on, a handle downloads nothing past the piece it reads until its reads
// go on in order for widenAfter; then it gets the file's whole readahead, once. Jumps, as a
// scan's are, keep it probing.
func TestTorrentFileHandle_ProbeReadahead(t *testing.T) {
	SetProbeReadahead(true)
	t.Cleanup(func() { SetProbeReadahead(false) })
	fake := &fakeTorrentReader{}
	f := &torrentFile{
		timeout: 5, stats: &readStats{}, log: zerolog.Nop(), len: 1 << 30,
		readerFunc: func() torrent.Reader { return fake },
		readahead:  16 << 20,
	}
	h := f.NewHandle()
	require.NotNil(t, h.load())
	require.Zero(t, fake.readaheadSet, "nothing ahead while probing")
	require.Zero(t, h.currentReadahead())

	a := h.activity()
	read := func(off int64, n int) {
		a.done(off, n)
		h.widenIfPlaying(a)
	}
	// headers, then jumps through the file, as ffprobe and a thumbnailer read
	read(0, 4<<20)
	for off := int64(100 << 20); off < 1<<30; off += 100 << 20 {
		read(off, 1<<20)
	}
	read(1<<30-(1<<20), 1<<20)
	require.Zero(t, fake.readaheadSet)
	require.True(t, h.probing.Load())

	// a player reading on from its start
	read(10<<20, 4<<20)
	read(14<<20, 3<<20)
	require.Zero(t, fake.readaheadSet, "7 MiB in order is still a probe")
	read(17<<20, 1<<20)
	require.Equal(t, f.playAhead(), fake.readaheadSet)
	require.Equal(t, f.playAhead(), h.currentReadahead())

	fake.readaheadSet = 0
	read(18<<20, 4<<20)
	require.Zero(t, fake.readaheadSet, "widened once")

	read(500<<20, 1<<20)
	require.Equal(t, int64(16<<20), fake.readaheadSet, "the usual readahead after a jump")
	require.Equal(t, int64(16<<20), h.currentReadahead())
}

func TestPlayAhead(t *testing.T) {
	t.Cleanup(func() { SetPlayAheadCache(0) })
	at := func(size, readahead int64) int64 { return (&torrentFile{len: size, readahead: readahead}).playAhead() }
	require.Equal(t, int64(32<<20), at(300<<20, 4<<20), "a short episode")
	require.Equal(t, int64(100<<20), at(2000<<20, 4<<20), "a part of a film")
	require.Equal(t, int64(256<<20), at(60<<30, 16<<20), "no more than so much")
	SetPlayAheadCache(512 << 20)
	require.Equal(t, int64(64<<20), at(60<<30, 16<<20), "what a small cache has room for")
	require.Equal(t, int64(4<<20), func() int64 { SetPlayAheadCache(8 << 20); return at(60<<30, 4<<20) }(), "never under the usual")
}

// aimedReader records where a client's reader would be downloading ahead of.
type aimedReader struct {
	fakeTorrentReader
	seeks []int64
	reads []error // the context's error at each read
}

func (r *aimedReader) Seek(off int64, _ int) (int64, error) {
	r.seeks = append(r.seeks, off)
	return off, nil
}

func (r *aimedReader) ReadContext(ctx context.Context, p []byte) (int, error) {
	r.reads = append(r.reads, ctx.Err())
	return len(p), nil
}

// Reads from disk keep the client downloading ahead of them, without ever waiting on it.
func TestReadAtWrapper_LocalReadsKeepDownloadingAhead(t *testing.T) {
	r := &aimedReader{}
	rw := newReadAtWrapper(r, time.Second, &readStats{}, zerolog.Nop()).(*readAtWrapper)
	rw.local = fakeLocal(func(p []byte, _ int64) (int, bool, error) { return len(p), true, nil })
	var ahead int64
	rw.ahead = func() int64 { return ahead }
	read := func(from, to int64) {
		for off := from; off < to; off += 128 << 10 {
			_, err := rw.ReadAt(make([]byte, 128<<10), off)
			require.NoError(t, err)
		}
	}

	read(0, 8<<20)
	require.Empty(t, r.seeks, "nothing is wanted ahead")

	ahead = 4 << 20
	read(8<<20, 16<<20)
	require.Len(t, r.seeks, 5, "once in every step, not every read")
	require.Equal(t, int64(16<<20)-1, r.seeks[4], "up to where the reads are")
	for _, err := range r.reads {
		require.ErrorIs(t, err, context.Canceled, "it mustn't wait")
	}

	ahead = 64 << 20
	read(16<<20+128<<10, 16<<20+256<<10)
	require.Len(t, r.seeks, 6, "a longer window is passed on at once")
}

// Without probe readahead, a handle has the file's readahead from its first read.
func TestTorrentFileHandle_NoProbeReadahead(t *testing.T) {
	fake := &fakeTorrentReader{}
	f := &torrentFile{
		timeout: 5, stats: &readStats{}, log: zerolog.Nop(),
		readerFunc: func() torrent.Reader { return fake },
		readahead:  16 << 20,
	}
	h := f.NewHandle()
	require.NotNil(t, h.load())
	require.Equal(t, int64(16<<20), fake.readaheadSet)
}

// addNamed adds a torrent of the files at paths, whose piece hashes, and so its own, depend on seed.
func addNamed(t *testing.T, seed byte, paths ...string) Torrent {
	t.Helper()
	info := metainfo.Info{Name: "Signal Hill", PieceLength: 1 << 14, Pieces: bytes.Repeat([]byte{seed}, 20*len(paths))}
	for _, p := range paths {
		info.Files = append(info.Files, metainfo.FileInfo{Path: []string{p}, Length: 1 << 14})
	}
	b, err := bencode.Marshal(info)
	require.NoError(t, err)
	to, err := Cli.AddTorrent(&metainfo.MetaInfo{InfoBytes: b})
	require.NoError(t, err)
	t.Cleanup(to.Drop)
	return TorrentWrapper{to}
}

// Two torrents with files of the same name: the first one's show, and the second's take their
// place when the first is removed, rather than being missing until a restart.
func TestTorrentFS_FilesOfTheSameName(t *testing.T) {
	first := addNamed(t, 1, "e1.mkv", "e2.mkv", "extras.zip")
	second := addNamed(t, 2, "e1.mkv", "e2.mkv", "e3.mkv", "extras.zip")
	tfs := NewTorrent(5, false)
	var logs bytes.Buffer
	tfs.log = zerolog.New(&logs)
	has := func(name string, want Torrent) {
		t.Helper()
		f, ok := tfs.s.Owned("/Signal Hill/" + name)
		require.True(t, ok, name)
		require.True(t, f.MatchHash(want.InfoHash().HexString()), name)
	}

	tfs.AddTorrent(first)
	tfs.AddTorrent(first)
	require.Empty(t, logs.String(), "adding the same torrent again is nothing to report")

	tfs.AddTorrent(second)
	require.Equal(t, 1, strings.Count(logs.String(), "\n"), logs.String())
	require.Contains(t, logs.String(), `"files":3`)
	has("e1.mkv", first)
	has("extras.zip", first)
	has("e3.mkv", second)

	tfs.RemoveTorrent(first.InfoHash().HexString())
	for _, name := range []string{"e1.mkv", "e2.mkv", "e3.mkv", "extras.zip"} {
		has(name, second)
	}
	require.Empty(t, tfs.hidden)

	// a hidden torrent that's removed itself doesn't come back with the other's removal
	tfs.AddTorrent(first)
	tfs.RemoveTorrent(first.InfoHash().HexString())
	tfs.RemoveTorrent(second.InfoHash().HexString())
	_, ok := tfs.s.Owned("/Signal Hill/e1.mkv")
	require.False(t, ok)
}
