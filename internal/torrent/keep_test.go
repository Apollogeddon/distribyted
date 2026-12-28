package torrent

import (
	"crypto/sha1"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"
)

func keepInfo(content []byte, pieceLen int64, files ...metainfo.FileInfo) *metainfo.Info {
	info := &metainfo.Info{Name: "Pack", PieceLength: pieceLen, Files: files}
	for off := 0; off < len(content); off += int(pieceLen) {
		h := sha1.Sum(content[off:min(off+int(pieceLen), len(content))])
		info.Pieces = append(info.Pieces, h[:]...)
	}
	return info
}

func TestPlanCopy_SplitsPiecesBetweenFiles(t *testing.T) {
	info := keepInfo(make([]byte, 25), 10,
		metainfo.FileInfo{Path: []string{"a"}, Length: 12},
		metainfo.FileInfo{Path: []string{"empty"}},
		metainfo.FileInfo{Path: []string{".pad", "3"}, Length: 3, ExtendedFileAttrs: metainfo.ExtendedFileAttrs{Attr: "p"}},
		metainfo.FileInfo{Path: []string{"sub", "b"}, Length: 10},
	)
	p, err := planCopy(info)
	require.NoError(t, err)
	require.Equal(t, []segment{{file: 0, n: 10}}, p.segments(0))
	require.Equal(t, []segment{{file: 0, off: 10, n: 2}, {file: -1, at: 2, n: 3}, {file: 3, at: 5, n: 5}}, p.segments(1))
	require.Equal(t, []segment{{file: 3, off: 5, n: 5}}, p.segments(2))
	require.Equal(t, int64(5), p.pieceSize(2))
	require.Equal(t, "Pack/sub/b", p.files[3].path)
	begin, end := p.pieces(3)
	require.Equal(t, []int{1, 3}, []int{begin, end})
	begin, end = p.pieces(1)
	require.Equal(t, begin, end)
}

func TestPlanCopy_Refuses(t *testing.T) {
	file := func(p ...string) *metainfo.Info {
		return keepInfo([]byte("x"), 10, metainfo.FileInfo{Path: p, Length: 1})
	}
	for _, p := range [][]string{{".."}, {"a", "..", "b"}, {"."}, {""}, {"/etc/x"}, {"a/b"}, {`a\b`}, {"a\x00b"}} {
		_, err := planCopy(file(p...))
		require.ErrorContains(t, err, "isn't safe to write", "%q", p)
	}
	twice := keepInfo([]byte("xy"), 10, metainfo.FileInfo{Path: []string{"a"}, Length: 1}, metainfo.FileInfo{Path: []string{"a"}, Length: 1})
	_, err := planCopy(twice)
	require.ErrorContains(t, err, "two files with the same name")

	noHashes := file("a")
	noHashes.Pieces = nil
	noHashes.MetaVersion = 2
	noHashes.Files = nil
	_, err = planCopy(noHashes)
	require.ErrorContains(t, err, "version 1 piece hashes")
}

// newTestCopy is a copy of a torrent with one file, whose part is written.
func newTestCopy(t *testing.T, content []byte) (*diskCopy, *os.Root) {
	t.Helper()
	dir := t.TempDir()
	d := &diskCopy{
		hash: "0123456789abcdef0123456789abcdef01234567", location: dir, edges: filepath.Join(t.TempDir(), "edges"),
		open: os.OpenRoot,
	}
	p, err := planCopy(keepInfo(content, 10, metainfo.FileInfo{Path: []string{"sub", "a"}, Length: int64(len(content))}))
	require.NoError(t, err)
	d.setPlan(p)
	d.setFile(0, copyFile{Path: p.files[0].path})
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	f, made, err := d.openPart(root, 0, p.files[0].path, p.files[0].length)
	require.NoError(t, err)
	require.True(t, made)
	_, err = f.WriteAt(content, 0)
	require.NoError(t, err)
	fi, err := f.Stat()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	for i := range p.hashes {
		d.setHas(i, true)
	}
	d.setFile(0, copyFile{Path: p.files[0].path, Stage: stageNaming, Size: fi.Size(), ModTime: fi.ModTime().UnixNano()})
	return d, root
}

func TestDiskCopy_ChecksWhatItReadsBack(t *testing.T) {
	content := []byte("twenty-five bytes of file")
	d, _ := newTestCopy(t, content)
	buf := make([]byte, 10)
	for i := range 3 {
		require.True(t, d.good(i, buf), "piece %d", i)
	}
	part := filepath.Join(d.location, filepath.FromSlash(d.partPath(0, "Pack/sub/a")))
	require.NoError(t, os.WriteFile(part, []byte("twenty-five bytes 0f file"), 0o600))
	require.True(t, d.good(0, buf))
	require.False(t, d.good(1, buf))

	// a piece that can't be read is gone, as one evicted is
	p := copyPiece{d, 2}
	require.True(t, p.Intact())
	require.NoError(t, os.Remove(part))
	_, err := p.ReadAt(buf, 0)
	require.Error(t, err)
	require.False(t, p.Intact())
}

// distribyted can stop at any point while a file gets its name.
func TestDiskCopy_SettlesAFileThatWasGettingItsName(t *testing.T) {
	const name = "Pack/sub/a"
	content := []byte("twenty-five bytes of file")

	d, root := newTestCopy(t, content)
	part := d.partPath(0, name)
	require.NoError(t, d.settle(root, 0))
	f, _ := d.file(0)
	require.Equal(t, stagePart, f.Stage, "before it got it")

	d, root = newTestCopy(t, content)
	if err := root.Link(local(part), local(name)); err == nil {
		require.NoError(t, d.settle(root, 0))
		f, _ = d.file(0)
		require.Equal(t, stageDone, f.Stage, "with both names")
		_, err = root.Lstat(local(part))
		require.ErrorIs(t, err, os.ErrNotExist)
	}

	d, root = newTestCopy(t, content)
	require.NoError(t, giveName(root, part, name))
	require.NoError(t, d.settle(root, 0))
	f, _ = d.file(0)
	require.Equal(t, stageDone, f.Stage, "after it")

	// someone else's file of that name isn't taken for it, or replaced
	d, root = newTestCopy(t, content)
	require.NoError(t, root.WriteFile(local(name), []byte("mine"), 0o600))
	require.NoError(t, d.settle(root, 0))
	f, _ = d.file(0)
	require.Equal(t, stagePart, f.Stage)
	require.ErrorContains(t, giveName(root, part, name), "a is already there")
	require.NoError(t, d.remove(removeAll))
	b, err := root.ReadFile(local(name))
	require.NoError(t, err)
	require.Equal(t, "mine", string(b))
}

func TestDiskCopy_RecordRoundTrip(t *testing.T) {
	d, _ := newTestCopy(t, []byte("twenty-five bytes of file"))
	d.setHas(1, false)
	k := &keeper{opts: KeepOptions{Edges: t.TempDir()}}
	back := k.restore(d.hash, d.record())
	back.setPlan(d.planned())
	require.True(t, back.has(0))
	require.False(t, back.has(1))
	require.Equal(t, int64(15), back.written(0))
	require.Equal(t, []string{"Pack/sub", "Pack"}, []string{back.dirs[1], back.dirs[0]})
}

func TestService_SetLocationIsRefusedByDefault(t *testing.T) {
	s := NewService(nil, &MockLoaderAdder{}, NewStats(), nil, 1, 1, false, false, NewTimings())
	t.Cleanup(s.cancel)
	require.ErrorIs(t, s.SetLocation(nil, t.TempDir()), ErrSaveFolder)
	require.Empty(t, s.Keeps())

	require.NoError(t, s.KeepCopies(nil, KeepOptions{}))
	t.Cleanup(s.StopKeeping)
	err := s.SetLocation(nil, t.TempDir())
	require.ErrorIs(t, err, ErrSaveFolder)
	require.ErrorContains(t, err, "torrent.save_folders")
}

// A folder of the configuration that isn't there most likely means its disk isn't.
func TestKeeper_DoesNotMakeAFolderOfTheConfiguration(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "disk")
	k := &keeper{opts: KeepOptions{Folders: []string{folder}}}
	require.ErrorIs(t, k.ready(filepath.Join(folder, "films")), ErrSaveMake)
	require.NoDirExists(t, folder)
	require.NoError(t, os.Mkdir(folder, 0o755))
	require.NoError(t, k.ready(filepath.Join(folder, "films", "new")))
	require.DirExists(t, filepath.Join(folder, "films", "new"))
	require.NoError(t, k.ready(folder))
}

func TestFreeSpace(t *testing.T) {
	if free, ok := freeSpace(t.TempDir()); ok {
		require.Positive(t, free)
	}
	_, ok := freeSpace(filepath.Join(t.TempDir(), "missing"))
	require.False(t, ok)
}

// A copy that was being made when its torrent went from the configuration isn't gone on with.
func TestService_ForgetsTheCopiesOfTorrentsNoLongerLoaded(t *testing.T) {
	hash := "0123456789abcdef0123456789abcdef01234567"
	db := &MockLoaderAdder{Kept: map[string][]byte{hash: []byte(`{"copy":{"location":"/x"}}`), "bad": []byte("{")}}
	s := NewService(nil, db, NewStats(), nil, 1, 1, false, false, NewTimings())
	t.Cleanup(s.cancel)
	require.NoError(t, s.KeepCopies(nil, KeepOptions{Edges: t.TempDir()}))
	t.Cleanup(s.StopKeeping)
	require.Contains(t, s.Keeps(), hash)
	s.keeper.torrentRemoved(hash, removeUnfinished)
	require.Empty(t, s.Keeps())
	require.NotContains(t, db.Kept, hash)
}

// Records of a version that didn't keep who a copy is for go by its folder, and those of a renamed
// route by its new name.
func TestService_KnowsWhoACopyIsFor(t *testing.T) {
	hash := func(c string) string { return strings.Repeat(c, 40) }
	folder := t.TempDir()
	db := &MockLoaderAdder{Kept: map[string][]byte{
		hash("a"): []byte(`{"copy":{"location":` + strconv.Quote(folder) + `},"finished":"2026-01-02T03:04:05Z"}`),
		hash("b"): []byte(`{"copy":{"location":"/elsewhere"},"owners":["old"]}`),
		hash("c"): []byte(`{"copy":{"location":` + strconv.Quote(folder) + `},"owners":[""]}`),
	}}
	s := NewService(nil, db, NewStats(), nil, 1, 1, false, false, NewTimings())
	t.Cleanup(s.cancel)
	require.NoError(t, s.KeepCopies(nil, KeepOptions{
		Edges: t.TempDir(), Routes: map[string]string{"films": folder}, Renamed: map[string]string{"old": "films"},
	}))
	t.Cleanup(s.StopKeeping)
	require.True(t, s.savedFor("films", hash("a")))
	require.True(t, s.savedFor("films", hash("b")))
	require.False(t, s.savedFor("films", hash("c")), "it's only in the same folder")
	require.False(t, s.savedFor("streams", hash("a")))
	require.Equal(t, KeepDone, s.Keeps()[hash("a")].State)
}

// Removing files from a disk that doesn't answer holds up nothing but adding that torrent again.
func TestKeeper_ADiskThatHangsHoldsUpNobodyElse(t *testing.T) {
	stuck, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	db := &MockLoaderAdder{Kept: map[string][]byte{stuck: []byte(`{"copy":{"location":"/x"},"owners":[""]}`)}}
	s := NewService(nil, db, NewStats(), nil, 1, 1, false, false, NewTimings())
	t.Cleanup(s.cancel)
	require.NoError(t, s.KeepCopies(nil, KeepOptions{Edges: t.TempDir()}))
	t.Cleanup(s.StopKeeping)
	k := s.keeper
	asked, answer := make(chan struct{}), make(chan struct{})
	k.jobs[stuck].cur.open = func(string) (*os.Root, error) {
		close(asked)
		<-answer
		return nil, os.ErrNotExist
	}
	removed := make(chan struct{})
	go func() {
		k.torrentRemoved(stuck, removeAll)
		close(removed)
	}()
	<-asked
	require.NoError(t, k.keep(other, keepFor{location: t.TempDir(), owner: keptByHand}))
	require.Contains(t, s.Keeps(), other)
	require.NotContains(t, s.Keeps(), stuck)

	again := make(chan error, 1)
	go func() { again <- k.keep(stuck, keepFor{location: t.TempDir(), owner: keptByHand}) }()
	select {
	case err := <-again:
		require.Fail(t, "its files are still being removed", "%v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(answer)
	<-removed
	require.NoError(t, <-again)
	require.Contains(t, s.Keeps(), stuck)
}

// Torrents that nobody has mustn't keep one that was just added waiting for each to have its turn.
func TestKeeper_NewOnesGoBeforeThoseThatHadATurn(t *testing.T) {
	stats := NewStats()
	s := NewService(nil, &MockLoaderAdder{}, stats, nil, 1, 1, false, false, NewTimings())
	t.Cleanup(s.cancel)
	k := &keeper{s: s, jobs: map[string]*keepJob{}, running: map[*keepJob]*keepRunning{}}
	stats.AddRoute("films")
	add := func(n byte, tried bool) *keepJob {
		tor := &mockTorrent{hash: metainfo.Hash{n}, info: keepInfo([]byte("film"), 10, metainfo.FileInfo{Path: []string{"a"}, Length: 4})}
		stats.Add("films", tor)
		hash := tor.hash.HexString()
		j := &keepJob{hash: hash, cur: k.newCopy(hash, t.TempDir()), tried: tried}
		k.jobs[hash], k.order = j, append(k.order, hash)
		return j
	}
	first := add(1, true)
	add(2, true)
	added := add(3, false)
	j, _ := k.next()
	require.Same(t, added, j)
	k.running[added] = &keepRunning{}
	j, tor := k.next()
	require.Same(t, first, j)
	require.Equal(t, first.hash, tor.InfoHash().HexString())

	require.Less(t, stallFor(0), stallFor(1))
}

func TestPieceCache_KnowsEachCopyOfAPiece(t *testing.T) {
	c := NewPieceCache(nil)
	content := []byte("0123456789" + "0123456789" + "else")
	a, _ := newTestCopy(t, content)
	b, _ := newTestCopy(t, content)
	for _, d := range []*diskCopy{a, b, a} {
		for i := range 3 {
			c.keepPiece(copyPiece{d, i})
		}
	}
	same, rest := a.planned().hash(0), a.planned().hash(2)
	require.ElementsMatch(t, []copyPiece{{a, 0}, {a, 1}, {b, 0}, {b, 1}}, c.keptLocked(same))
	require.ElementsMatch(t, []copyPiece{{a, 2}, {b, 2}}, c.keptLocked(rest))
	// one that only begins the same is another
	require.Empty(t, c.keptLocked(same[:39]+string("0123456789abcdef"[(same[39]+1)%16])))

	c.dropKept(func(d *diskCopy) bool { return d == a })
	require.ElementsMatch(t, []copyPiece{{b, 0}, {b, 1}}, c.keptLocked(same))
	c.keepPiece(copyPiece{b, 1})
	require.Len(t, c.keptLocked(same), 2)
	c.dropKept(func(d *diskCopy) bool { return d == b })
	require.Empty(t, c.keptLocked(same))
	require.Empty(t, c.keptMore)
}
