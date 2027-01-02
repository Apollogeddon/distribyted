package fs

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Apollogeddon/distribyted/internal/iio"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	tstorage "github.com/anacrolix/torrent/storage"
	"github.com/nwaples/rardecode/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// Something made under a file isn't kept half there: it could be opened though no folder
// listed it, and would count as a link to its torrent, which then never went.
func TestStorage_AddUnderAFileLeavesNothing(t *testing.T) {
	c, err := NewContainerFs(nil)
	require.NoError(t, err)
	require.NoError(t, c.s.Add(&hashedFile{NewMemoryFile([]byte("film")), "h1"}, "/film.mkv"))
	require.NoError(t, c.s.Add(&hashedFile{NewMemoryFile([]byte("film")), "h2"}, "/other.mkv"))

	require.Error(t, c.Link("/other.mkv", "/film.mkv/link.mkv"))
	_, err = c.Open("/film.mkv/link.mkv")
	require.Error(t, err)

	var gone []string
	c.OnLastReferenceRemoved(func(h string) { gone = append(gone, h) })
	require.NoError(t, c.Remove("/other.mkv"))
	require.Equal(t, []string{"h2"}, gone)
}

// A route that can't be mounted is refused whole, and what was there stays.
func TestContainer_RouteUnderAFileIsRefused(t *testing.T) {
	c, err := NewContainerFs(nil)
	require.NoError(t, err)
	require.NoError(t, c.Create("/films"))
	require.Error(t, c.AddFS("/films/new", NewMemory()))
	_, err = c.Open("/films/new")
	require.Error(t, err)
	f, err := c.Open("/films")
	require.NoError(t, err)
	require.False(t, f.IsDir())

	_, err = NewContainerFs(map[string]Filesystem{"/a": NewMemory(), "a": NewMemory()})
	require.ErrorIs(t, err, os.ErrExist)
}

// A change that fails is reported, records nothing, and leaves what it was to move.
func TestContainer_FailedChangesKeepTheEntry(t *testing.T) {
	c, err := NewContainerFs(nil)
	require.NoError(t, err)
	require.NoError(t, c.Create("/a.mkv"))
	require.NoError(t, c.Create("/b.txt"))
	recorded := func(string, string) { t.Error("recorded a change that failed") }
	c.OnLinkAdded(recorded)
	c.OnLinkRenamed(recorded)
	c.OnEntryMade(func(string, bool) { t.Error("recorded an entry that wasn't made") })
	c.OnLinkRemoved(func(string) { t.Error("recorded a removal that failed") })

	require.Error(t, c.Rename("/a.mkv", "/b.txt/a.mkv"))
	require.ErrorIs(t, c.Rename("/none", "/c"), os.ErrNotExist)
	require.ErrorIs(t, c.Rename("/a.mkv", "/b.txt"), os.ErrExist)
	require.Error(t, c.Mkdir("/b.txt/folder"))
	require.ErrorIs(t, c.Mkdir("/b.txt"), os.ErrExist)
	require.Error(t, c.Create("/b.txt/file"))
	require.ErrorIs(t, c.Rmdir("/none"), os.ErrNotExist)
	require.ErrorIs(t, c.Remove("/none"), os.ErrNotExist)
	require.ErrorIs(t, c.Link("/none", "/c"), os.ErrNotExist)
	files, err := c.ReadDir("/")
	require.NoError(t, err)
	require.Len(t, files, 2)
}

// Removing a folder with something in it would leave what's inside listed nowhere, and its
// torrent with a link nobody could find to remove.
func TestContainer_FullFolderIsntRemoved(t *testing.T) {
	c, err := NewContainerFs(nil)
	require.NoError(t, err)
	require.NoError(t, c.Create("/library/film/a.mkv"))
	c.OnLinkRemoved(func(p string) { t.Errorf("recorded the removal of %s", p) })
	for _, p := range []string{"/library", "/library/film"} {
		require.ErrorIs(t, c.Remove(p), ErrNotEmpty)
		require.ErrorIs(t, c.Rmdir(p), ErrNotEmpty)
	}
	require.ErrorIs(t, c.Rename("/library/film", "/library/moved"), ErrNotEmpty)
	_, err = c.Open("/library/moved")
	require.ErrorIs(t, err, os.ErrNotExist, "nothing is left at the new path")
	files, err := c.ReadDir("/library/film")
	require.NoError(t, err)
	require.Contains(t, files, "a.mkv")
}

func TestMemory_FailedChanges(t *testing.T) {
	m := NewMemory()
	require.NoError(t, m.Create("/a"))
	require.NoError(t, m.Create("/b"))
	require.ErrorIs(t, m.Link("/none", "/c"), os.ErrNotExist)
	require.ErrorIs(t, m.Rename("/none", "/c"), os.ErrNotExist)
	require.ErrorIs(t, m.Rename("/a", "/b"), os.ErrExist)
	_, err := m.Open("/a")
	require.NoError(t, err)
}

// sevenZipOf is a 7z archive holding one file, stored, so no tool is needed to make it.
func sevenZipOf(name string, data []byte) []byte {
	sum := binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(data))
	n := byte(len(data)) // under 128, so each number is one byte
	var utf16Name []byte
	for _, c := range name {
		utf16Name = binary.LittleEndian.AppendUint16(utf16Name, uint16(c))
	}
	utf16Name = append(utf16Name, 0, 0)

	h := []byte{
		0x01, 0x04, // header, streams
		0x06, 0, 1, 0x09, n, 0, // one packed stream at 0
		0x07, 0x0B, 1, 0, 1, 0x01, 0x00, 0x0C, n, 0x0A, 1, // one folder, copied
	}
	h = append(h, sum...)
	h = append(h, 0, 0x08, 0, 0, 0x05, 1, 0x11, byte(len(utf16Name)+1), 0) // one file, named
	h = append(append(h, utf16Name...), 0, 0)

	start := binary.LittleEndian.AppendUint64(nil, uint64(len(data)))
	start = binary.LittleEndian.AppendUint64(start, uint64(len(h)))
	start = binary.LittleEndian.AppendUint32(start, crc32.ChecksumIEEE(h))
	b := []byte{'7', 'z', 0xBC, 0xAF, 0x27, 0x1C, 0, 4}
	b = binary.LittleEndian.AppendUint32(b, crc32.ChecksumIEEE(start))
	return append(append(append(b, start...), data...), h...)
}

func readEntry(t *testing.T, fs Filesystem, p string) string {
	t.Helper()
	f, err := fs.Open(p)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(f)
	require.NoError(t, err)
	return string(b)
}

func TestSevenZip_ReadsAFile(t *testing.T) {
	b := sevenZipOf("book.txt", []byte("hello"))
	a := NewArchive(newCBR(b), int64(len(b)), &SevenZip{})
	files, err := a.ReadDir("/")
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, int64(5), files["book.txt"].Size())
	require.Equal(t, "hello", readEntry(t, a, "/book.txt"))
	require.NoError(t, a.Close())
}

func TestZip_FoldersAndNestedArchives(t *testing.T) {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	_, err := zw.Create("season/")
	require.NoError(t, err)
	w, err := zw.Create("season/pack.zip")
	require.NoError(t, err)
	_, err = w.Write(zipOf(t, "inside.txt", "hello"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	a := NewArchive(newCBR(b.Bytes()), int64(b.Len()), &Zip{})
	files, err := a.ReadDir("/season")
	require.NoError(t, err)
	require.Len(t, files, 1, "the folder's own entry isn't a file in it")
	root, err := a.Open("/")
	require.NoError(t, err)
	require.True(t, root.IsDir())
	_, err = a.Open("/season/none")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRar_Unreadable(t *testing.T) {
	b := storedRar(map[string][]byte{"a.txt": []byte("a")}, []string{"a.txt"})
	for _, n := range []int{0, 3, 15} {
		_, err := (&Rar{}).getFiles(newCBR(b[:n]), int64(n))
		require.Error(t, err, n)
	}
	// the solid reader looks for the entry from the archive's start
	vols := rardecode.FileSystem(volumes{name: "a.rar", r: newCBR(b), size: int64(len(b))})
	_, err := openSolidEntry("a.rar", vols, "b.txt")
	require.ErrorIs(t, err, os.ErrNotExist)
	r, err := openSolidEntry("a.rar", vols, "a.txt")
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, "a", string(got))
}

// An entry that can't be extracted fails to read, each time, and the next handle can try again.
func TestArchiveFile_CantBeExtracted(t *testing.T) {
	fail := true
	f := NewArchiveFile(func() (io.Reader, error) {
		if fail {
			return nil, errors.New("bad method")
		}
		return bytes.NewReader([]byte("hello")), nil
	}, 5)
	h := f.NewHandle()
	for range 2 {
		_, err := h.Read(make([]byte, 5))
		require.ErrorContains(t, err, "bad method")
		_, err = h.ReadAt(make([]byte, 5), 0)
		require.ErrorContains(t, err, "bad method")
	}
	fail = false
	b := make([]byte, 5)
	_, err := h.ReadAt(b, 0)
	require.NoError(t, err)
	require.Equal(t, "hello", string(b))
	require.NoError(t, h.Close())
	_, err = h.ReadAt(b, 0)
	require.ErrorIs(t, err, os.ErrClosed)
}

// crashing7z lists files but no streams for them. That crashed the 7z reader until its 1.6.6, and on
// Windows a memory fault can end the process whatever recovers, so it has to be an error by itself.
const crashing7z = "7z\xbc\xaf'\x1c00X9\xa9,\x05\x00\x00\x00\x00\x00\x00\x00.\x00\x00\x00\x00\x00\x00\x00*]\xc2/00000\x01\x04\x00\x050\x00\x00"

// Opening a folder runs in the mount's own goroutine, where a panic would end distribyted and
// every stream with it, so an archive that crashes its reader is only a broken archive.
func TestArchive_ReaderThatPanics(t *testing.T) {
	damaged := NewArchive(newCBR([]byte(crashing7z)), int64(len(crashing7z)), &SevenZip{})
	_, err := damaged.ReadDir("/")
	require.Error(t, err)
	require.NotErrorIs(t, err, errArchivePanic)

	a := NewArchive(newCBR(nil), 0, panickingLoader{})
	for range 2 {
		_, err := a.ReadDir("/")
		require.ErrorIs(t, err, errArchivePanic)
	}

	for name, open := range map[string]func() (io.Reader, error){
		"open": func() (io.Reader, error) { panic("bad entry") },
		"read": func() (io.Reader, error) { return panickingReader{}, nil },
	} {
		h := NewArchiveFile(open, 5).NewHandle()
		_, err := h.Read(make([]byte, 5))
		require.ErrorIs(t, err, errArchivePanic, name)
		require.NoError(t, h.Close())
	}
}

type panickingLoader struct{}

func (panickingLoader) getFiles(iio.Reader, int64) (map[string]*ArchiveFile, error) {
	panic("bad listing")
}

type panickingReader struct{}

func (panickingReader) Read([]byte) (int, error) { panic("bad data") }

// Any bytes at all can be behind an archive's name: listing them fails or gives files under
// the archive's own root, and reading one never gives more than its size.
func FuzzArchive(f *testing.F) {
	var folder bytes.Buffer
	zw := zip.NewWriter(&folder)
	_, _ = zw.Create("../../up.txt")
	_, _ = zw.Create("a/")
	_ = zw.Close()
	f.Add(uint8(0), folder.Bytes())
	f.Add(uint8(1), storedRar(map[string][]byte{"a.txt": []byte("a")}, []string{"a.txt"}))
	f.Add(uint8(2), sevenZipOf("a.txt", []byte("hello")))
	f.Add(uint8(2), []byte("7z\xbc\xaf\x27\x1c"))
	f.Add(uint8(2), []byte(crashing7z))
	for name, kind := range map[string]uint8{"a.zip": 0, "copy.zip": 0, "a.rar": 1, "copy.rar": 1, "split.part1.rar": 1, "locked.rar": 1, "a.7z": 2, "locked.7z": 2} {
		b, err := os.ReadFile("../testenv/testdata/formats/" + name) //nolint:gosec // G304: this repository's own samples
		if err != nil {
			f.Fatal(err)
		}
		f.Add(kind, b)
	}
	f.Fuzz(func(t *testing.T, kind uint8, b []byte) {
		l := []loader{&Zip{}, &Rar{}, &SevenZip{}}[kind%3]
		files, err := listArchive(l, newCBR(b), int64(len(b)))
		if err != nil {
			return
		}
		root := string(os.PathSeparator)
		for name, file := range files {
			if name != filepath.Join(root, name) {
				t.Errorf("%q isn't under the archive's root", name)
			}
			if file.Size() < 0 || file.Size() > 1<<20 {
				continue
			}
			h := file.NewHandle()
			if n, _ := io.Copy(io.Discard, h); n > file.Size() {
				t.Errorf("%q: read %d of %d bytes", name, n, file.Size())
			}
			_ = h.Close()
		}
	})
}

// The cached map and the bytes ahead follow which pieces are there, not how many.
func TestPieceSync_CachedAhead(t *testing.T) {
	const pieceLen = 16 << 10
	data := bytes.Repeat([]byte{1}, 4*pieceLen)
	info := metainfo.Info{Name: "film.mkv", PieceLength: pieceLen, Length: int64(len(data))}
	require.NoError(t, info.GeneratePieces(func(metainfo.FileInfo) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}))
	ib, err := bencode.Marshal(info)
	require.NoError(t, err)
	mi := &metainfo.MetaInfo{InfoBytes: ib}

	// the first and last pieces on disk are blank, so only the two between pass their check
	file := filepath.Join(t.TempDir(), "film.mkv")
	onDisk := make([]byte, len(data))
	copy(onDisk[pieceLen:3*pieceLen], data)
	require.NoError(t, os.WriteFile(file, onDisk, 0o600))
	st := tstorage.NewFileWithCompletion(filepath.Dir(file), tstorage.NewMapPieceCompletion())
	defer func() { _ = st.Close() }()
	cl := newSwarmClient(t)
	to, _, err := cl.AddTorrentSpec(&torrent.TorrentSpec{
		AddTorrentOpts: torrent.AddTorrentOpts{InfoHash: mi.HashInfoBytes(), InfoBytes: ib, Storage: st},
	})
	require.NoError(t, err)
	waitForInfo(t, to)
	t.Cleanup(to.Drop)
	require.NoError(t, to.VerifyDataContext(t.Context()))

	s := newPieceSync(to.Files()[0])
	require.Eventually(t, func() bool { return s.cached(1) && s.cached(2) }, swarmTimeout, 10*time.Millisecond)
	require.Equal(t, []bool{false, true, true, false}, s.segments(4))
	require.Zero(t, s.cachedAhead(0))
	require.Equal(t, int64(2*pieceLen-100), s.cachedAhead(pieceLen+100))
	require.Zero(t, s.cachedAhead(4*pieceLen))

	f := &torrentFile{pieces: s}
	segs := f.cachedSegments()
	require.Len(t, segs, cachedSegments)
	require.False(t, segs[0])
	require.True(t, segs[cachedSegments/2])
	require.NoError(t, to.Piece(2).Storage().MarkNotComplete())
	require.Eventually(t, func() bool { return !s.cached(2) }, swarmTimeout, 10*time.Millisecond)
	require.Equal(t, segs, f.cachedSegments(), "kept for a while, as reading it asks storage about every piece")
	segmentCache.Lock()
	segmentCache.m[f] = segmentEntry{at: time.Now().Add(-segmentsTTL), segs: segs}
	segmentCache.m[&torrentFile{}] = segmentEntry{at: time.Now().Add(-2 * time.Minute)}
	kept := len(segmentCache.m)
	segmentCache.Unlock()
	require.False(t, f.cachedSegments()[cachedSegments/2], "then read again")
	segmentCache.Lock()
	require.Less(t, len(segmentCache.m), kept, "and one long unused is dropped")
	segmentCache.Unlock()
}

func TestRecordAbandoned_KeepsTheLatest(t *testing.T) {
	start := time.Now().Add(time.Hour) // later than any other test's
	t.Cleanup(func() {
		abandonedReads.Lock()
		abandonedReads.at = nil
		abandonedReads.Unlock()
	})
	for i := range maxAbandonedKept + 10 {
		recordAbandoned(start.Add(time.Duration(i) * time.Second))
	}
	require.Equal(t, maxAbandonedKept, AbandonedSince(start.Add(-time.Second)))
	require.Equal(t, 9, AbandonedSince(start.Add(maxAbandonedKept*time.Second)))
}

func TestReadAtWrapper_SmallReads(t *testing.T) {
	require.Nil(t, newReadAtWrapper(nil, time.Second, &readStats{}, zerolog.Nop()))
	stub := &stubTorrentReader{data: []byte("DATA")}
	r := newReadAtWrapper(stub, time.Second, &readStats{}, zerolog.Nop()).(*readAtWrapper)
	for _, read := range []func([]byte) (int, error){
		r.Read,
		func(p []byte) (int, error) { return r.ReadAt(p, 0) },
		func(p []byte) (int, error) { return r.readFrom(p, 0) },
	} {
		n, err := read(nil)
		require.NoError(t, err)
		require.Zero(t, n)
	}
	require.Zero(t, stub.reads.Load(), "an empty read asks nobody")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := r.ReadContext(ctx, make([]byte, 4))
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, stub.reads.Load())
	n, err := r.ReadContext(t.Context(), make([]byte, 4))
	require.NoError(t, err)
	require.Equal(t, 4, n)
}
