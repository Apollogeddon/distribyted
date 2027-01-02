package testenv

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

// splitRar cuts content, stored uncompressed under name, into the files of a RAR 4 archive of
// n parts.
func splitRar(name string, content []byte, n int, newNames bool) [][]byte {
	le := binary.LittleEndian
	var parts [][]byte
	size := (len(content) + n - 1) / n
	for i := range n {
		data := content[i*size : min((i+1)*size, len(content))]
		b := []byte{0x52, 0x61, 0x72, 0x21, 0x1a, 0x07, 0x00}
		header := func(h []byte) {
			b = le.AppendUint16(b, uint16(crc32.ChecksumIEEE(h)))
			b = append(b, h...)
		}
		flags := uint16(0x0001) // one of several
		if newNames {
			flags |= 0x0010
		}
		if i == 0 {
			flags |= 0x0100
		}
		h := le.AppendUint16([]byte{0x73}, flags)
		h = le.AppendUint16(h, 13)
		header(append(h, make([]byte, 6)...))

		flags = 0x8000
		if i > 0 {
			flags |= 0x0001 // goes on from the one before
		}
		if i < n-1 {
			flags |= 0x0002 // goes on in the next
		}
		h = le.AppendUint16([]byte{0x74}, flags)
		h = le.AppendUint16(h, uint16(32+len(name)))
		h = le.AppendUint32(h, uint32(len(data)))
		h = le.AppendUint32(h, uint32(len(content)))
		h = append(h, 0)
		h = le.AppendUint32(h, crc32.ChecksumIEEE(data))
		h = le.AppendUint32(h, 0)
		h = append(h, 20, 0x30) // stored
		h = le.AppendUint16(h, uint16(len(name)))
		h = le.AppendUint32(h, 0x20)
		header(append(h, name...))
		b = append(b, data...)

		flags = 0x4000
		if i < n-1 {
			flags |= 0x0001
		}
		header(le.AppendUint16(le.AppendUint16([]byte{0x7b}, flags), 7))
		parts = append(parts, b)
	}
	return parts
}

func deflatedZip(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name)
	require.NoError(t, err)
	_, err = w.Write(content)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// Archives open as folders, in capitals or split over several files, and anything in them reads
// back from anywhere; a route told to shows each as the file it is, wherever it's linked.
func TestArchives(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	content := []byte(strings.Repeat("0123456789abcdef", 20_000)) // 320 kB
	for i := range content {
		content[i] ^= byte(i >> 8)
	}
	stored, packed := storedZip(t, "disc.bin", content), deflatedZip(t, "disc.bin", content)
	files := []PackFile{
		{[]string{"stored.zip"}, stored},
		{[]string{"LOUD.ZIP"}, packed},
		{[]string{"cut.zip.001"}, stored[:100_000]},
		{[]string{"cut.zip.002"}, stored[100_000:200_000]},
		{[]string{"cut.zip.003"}, stored[200_000:]},
		{[]string{"Film.part2.rar"}, []byte("not a part of anything")},
	}
	for i, b := range splitRar("disc.bin", content, 12, true) {
		files = append(files, PackFile{[]string{fmt.Sprintf("new.part%02d.rar", i+1)}, b})
	}
	for i, b := range splitRar("disc.bin", content, 3, false) {
		files = append(files, PackFile{[]string{[]string{"old.rar", "old.r00", "old.r01"}[i]}, b})
	}
	// its second part is missing
	files = append(files, PackFile{[]string{"short.part1.rar"}, splitRar("disc.bin", content, 2, true)[0]})

	seeder, err := NewSeeder()
	require.NoError(t, err)
	t.Cleanup(seeder.Stop)
	mi, err := seeder.AddPack("set", files, 32<<10)
	require.NoError(t, err)
	host, port := splitHostPort(t, seeder.PeerAddr())

	start := func(t *testing.T, plain bool) *TestApp {
		t.Helper()
		app, err := NewTestApp()
		require.NoError(t, err)
		t.Cleanup(app.Close)
		if plain {
			app.Service.ShowArchivesAsFiles("roms")
		}
		require.NoError(t, app.Service.AddTorrentMetaInfo("roms", &mi))
		tm, ok := app.Client.Torrent(mi.HashInfoBytes())
		require.True(t, ok)
		tm.AddPeers([]torrent.PeerInfo{{Addr: &net.TCPAddr{IP: net.ParseIP(host), Port: int(port)}}})
		return app
	}
	isDir := func(t *testing.T, app *TestApp, p string) bool {
		t.Helper()
		f, err := app.FS.Open(p)
		require.NoError(t, err, p)
		defer func() { _ = f.Close() }()
		return f.IsDir()
	}

	t.Run("folders", func(t *testing.T) {
		app := start(t, false)
		require.NoError(t, app.FS.Link("/roms/set/new.part01.rar", "/library/new.rar"))
		for _, p := range []string{
			"/roms/set/stored.zip", "/roms/set/LOUD.ZIP", "/roms/set/cut.zip.001",
			"/roms/set/new.part01.rar", "/roms/set/old.rar", "/library/new.rar",
		} {
			f, err := app.FS.Open(p + "/disc.bin")
			require.NoError(t, err, p)
			require.Equal(t, int64(len(content)), f.Size(), p)
			// from all over, more in total than the file holds, then to its end and past it
			got := make([]byte, 50_000)
			for i := range 20 {
				off := (i * 7919 * 13) % (len(content) - len(got))
				n, err := f.ReadAt(got, int64(off))
				require.NoError(t, err, "%s at %d", p, off)
				require.Equal(t, content[off:off+n], got[:n], "%s at %d", p, off)
				require.Len(t, got, n)
			}
			n, err := f.ReadAt(got, int64(len(content)-10))
			require.ErrorIs(t, err, io.EOF, p)
			require.Equal(t, content[len(content)-10:], got[:n], p)
			_, err = f.ReadAt(got, int64(len(content)))
			require.ErrorIs(t, err, io.EOF, p)
			whole, err := io.ReadAll(f)
			require.NoError(t, err, p)
			require.True(t, bytes.Equal(content, whole), p)
			require.NoError(t, f.Close())
		}
		for _, p := range []string{"/roms/set/new.part02.rar", "/roms/set/new.part12.rar", "/roms/set/old.r00", "/roms/set/cut.zip.002"} {
			require.False(t, isDir(t, app, p), "%s is a part, which stays a file", p)
		}
		_, err := app.FS.Open("/roms/set/short.part1.rar/disc.bin")
		require.Error(t, err, "one with a part missing can't be listed")
	})

	t.Run("files", func(t *testing.T) {
		app := start(t, true)
		require.NoError(t, app.FS.Link("/roms/set/stored.zip", "/library/stored.zip"))
		for _, p := range []string{"/roms/set/stored.zip", "/roms/set/LOUD.ZIP", "/roms/set/new.part01.rar", "/library/stored.zip"} {
			require.False(t, isDir(t, app, p), p)
		}
		f, err := app.FS.Open("/library/stored.zip")
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		got, err := io.ReadAll(f)
		require.NoError(t, err)
		require.True(t, bytes.Equal(stored, got))
	})
}

// Once half of a track or a chapter was read, the next one by number is downloaded whole; reading
// its tags isn't enough.
func TestNextFile_ForSmallFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	var files []PackFile
	for _, n := range []string{"Track 1.mp3", "Track 2.mp3", "Track 10.mp3"} {
		files = append(files, PackFile{[]string{n}, randomContent(uint64(50+len(files)), 2<<20)})
	}
	e := newKeepEnv(t)
	e.cache = 64 << 20
	e.start()
	dtorrent.PrepareNextEpisodes(e.app.Service, e.app.FS)
	e.add("album", files)
	get := func(n string) int64 { return readiness(t, e.app, "/"+keepRoute+"/album/"+n).Cached }

	f, err := e.app.FS.Open("/" + keepRoute + "/album/Track 2.mp3")
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	readRange(t, f, 0, 128<<10)
	readRange(t, f, 2<<20-128<<10, 2<<20)
	time.Sleep(300 * time.Millisecond)
	require.Zero(t, get("Track 10.mp3"), "its tags were read, not the track")

	readRange(t, f, 0, 3<<19)
	require.Eventually(t, func() bool { return get("Track 10.mp3") == 2<<20 }, 30*time.Second, 20*time.Millisecond)
	require.Zero(t, get("Track 1.mp3"))
}

// Entries in different parts of a split archive are read at once, each at its own place.
func TestArchives_ReadAtOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	content := randomContent(9, 2<<20)
	cut, files := storedZip(t, "disc.bin", content), []PackFile(nil)
	for i := range 8 {
		size := len(cut)/8 + 1
		files = append(files, PackFile{[]string{fmt.Sprintf("cut.zip.%03d", i+1)}, cut[i*size : min((i+1)*size, len(cut))]})
	}
	for i, b := range splitRar("disc.bin", content, 8, true) {
		files = append(files, PackFile{[]string{fmt.Sprintf("new.part%d.rar", i+1)}, b})
	}
	e := newKeepEnv(t)
	e.cache = 64 << 20
	e.start()
	e.add("set", files)
	for _, a := range []string{"cut.zip.001", "new.part1.rar"} {
		f, err := e.app.FS.Open("/" + keepRoute + "/set/" + a + "/disc.bin")
		require.NoError(t, err)
		var wg sync.WaitGroup
		for i := range 6 {
			wg.Go(func() {
				got := make([]byte, 64<<10)
				for off := i * 300_000; off < i*300_000+500_000; off += len(got) {
					n, err := f.ReadAt(got, int64(off))
					assert.NoError(t, err, "%s at %d", a, off)
					assert.True(t, bytes.Equal(content[off:off+n], got[:n]), "%s at %d", a, off)
				}
			})
		}
		wg.Wait()
		require.NoError(t, f.Close())
	}
}

// A part that another torrent's file of the same name kept from showing is found once that
// torrent is removed.
func TestArchives_PartShowsLater(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	content := randomContent(11, 300<<10)
	cut := storedZip(t, "disc.bin", content)
	parts := splitRar("disc.bin", content, 2, true)
	e := newKeepEnv(t)
	e.cache = 64 << 20
	e.start()
	first := e.add("set", []PackFile{{[]string{"new.part2.rar"}, []byte("something else")}, {[]string{"cut.zip.002"}, []byte("as well")}})
	e.add("set", []PackFile{
		{[]string{"new.part1.rar"}, parts[0]},
		{[]string{"new.part2.rar"}, parts[1]},
		{[]string{"cut.zip.001"}, cut[:100_000]},
		{[]string{"cut.zip.002"}, cut[100_000:]},
	})
	paths := []string{"/" + keepRoute + "/set/new.part1.rar/disc.bin", "/" + keepRoute + "/set/cut.zip.001/disc.bin"}
	for _, p := range paths {
		_, err := e.app.FS.Open(p)
		require.Error(t, err, p)
	}
	require.NoError(t, e.app.Service.RemoveFromHash(keepRoute, first))
	for _, p := range paths {
		f, err := e.app.FS.Open(p)
		require.NoError(t, err, p)
		got, err := io.ReadAll(f)
		require.NoError(t, err, p)
		require.True(t, bytes.Equal(content, got), p)
		require.NoError(t, f.Close())
	}
}
