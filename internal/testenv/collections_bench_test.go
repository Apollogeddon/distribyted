package testenv

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net"
	"path"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/stretchr/testify/require"

	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

// BenchmarkCollections opens collections of files that aren't films the way the apps for them
// do, on the cable profile, each from an empty cache:
//
//   - album: a track read through as a player buffers it, a pause, then the next one's first byte
//   - photos: each photo of a folder opened in turn, as a slide show does
//   - books: the start and end of every book, as a library scan reads them
//   - comic: a page from the middle of a comic, after the index at its end
//   - zipped: a read near the end of an uncompressed disc image in a .zip
//   - image: reads all over a disc image that isn't in an archive
//
// ms/open is how long one file, page or read took, and MiB-downloaded what it all cost.
func BenchmarkCollections(b *testing.B) {
	const mib = 1 << 20
	pack := func(ext string, n, size int) (files []PackFile) {
		for i := range n {
			files = append(files, PackFile{[]string{fmt.Sprintf("%d%s", i+1, ext)}, randomContent(uint64(100+i), size)})
		}
		return files
	}
	readAt := func(b *testing.B, f dfs.File, n int, off int64) {
		b.Helper()
		_, err := f.ReadAt(make([]byte, n), off)
		if err != nil {
			require.ErrorIs(b, err, io.EOF)
		}
	}

	for _, c := range []struct {
		name  string
		files []PackFile
		// use returns how many opens it timed, and how long they took
		use func(b *testing.B, open func(string) dfs.File) (int, time.Duration)
	}{
		{"album", pack(".flac", 4, 24*mib), func(b *testing.B, open func(string) dfs.File) (int, time.Duration) {
			var took time.Duration
			for i := range 4 {
				start := time.Now()
				f := open(fmt.Sprintf("%d.flac", i+1))
				readAt(b, f, 64<<10, 0)
				if i > 0 {
					took += time.Since(start)
				}
				for off := int64(0); off < f.Size(); off += 128 << 10 {
					readAt(b, f, 128<<10, off)
				}
				_ = f.Close()
				time.Sleep(3 * time.Second) // it plays from the player's buffer
			}
			return 3, took
		}},
		{"photos", pack(".jpg", 24, 3*mib), func(b *testing.B, open func(string) dfs.File) (int, time.Duration) {
			var took time.Duration
			for i := range 24 {
				start := time.Now()
				f := open(fmt.Sprintf("%d.jpg", i+1))
				for off := int64(0); off < f.Size(); off += 128 << 10 {
					readAt(b, f, 128<<10, off)
				}
				took += time.Since(start)
				_ = f.Close()
				time.Sleep(time.Second) // it's looked at
			}
			return 24, took
		}},
		{"books", pack(".epub", 24, 5*mib), func(b *testing.B, open func(string) dfs.File) (int, time.Duration) {
			start := time.Now()
			for i := range 24 {
				f := open(fmt.Sprintf("%d.epub", i+1))
				readAt(b, f, 64<<10, f.Size()-64<<10)
				readAt(b, f, 64<<10, 0)
				_ = f.Close()
			}
			return 24, time.Since(start)
		}},
		{"comic", pack(".cbz", 2, 48*mib), func(b *testing.B, open func(string) dfs.File) (int, time.Duration) {
			start := time.Now()
			f := open("1.cbz")
			readAt(b, f, 64<<10, f.Size()-64<<10)
			readAt(b, f, mib, 20*mib)
			_ = f.Close()
			return 1, time.Since(start)
		}},
		{"zipped", []PackFile{{[]string{"1.zip"}, storedZip(b, "disc.iso", randomContent(7, 64*mib))}, {[]string{"2.txt"}, []byte("x")}}, func(b *testing.B, open func(string) dfs.File) (int, time.Duration) {
			start := time.Now()
			f := open("1.zip/disc.iso")
			readAt(b, f, 64<<10, 60*mib)
			_ = f.Close()
			return 1, time.Since(start)
		}},
		{"image", pack(".iso", 2, 64*mib), func(b *testing.B, open func(string) dfs.File) (int, time.Duration) {
			start := time.Now()
			f := open("1.iso")
			for _, off := range []int64{0, 50, 12, 37, 25, 61} {
				readAt(b, f, 64<<10, off*mib)
			}
			_ = f.Close()
			return 6, time.Since(start)
		}},
	} {
		b.Run(c.name, func(b *testing.B) {
			seeder, err := NewSeeder()
			require.NoError(b, err)
			defer seeder.Stop()
			mi, err := seeder.AddPack("pack", c.files, mib)
			require.NoError(b, err)
			host, port := splitHostPort(b, seeder.PeerAddr())

			var opens int
			var took time.Duration
			var downloaded int64
			for range b.N {
				b.StopTimer()
				app, err := NewTestAppNoDefaultDialer()
				require.NoError(b, err)
				dtorrent.PrepareNextEpisodes(app.Service, app.FS)
				app.Client.AddDialer(ThrottledDialer{Latency: 20 * time.Millisecond, BytesPerSecond: 12 * mib})
				require.NoError(b, app.Service.AddTorrentMetaInfo("bench", &mi))
				t, ok := app.Client.Torrent(mi.HashInfoBytes())
				require.True(b, ok)
				t.AddPeers([]torrent.PeerInfo{{Addr: &net.TCPAddr{IP: net.ParseIP(host), Port: int(port)}}})
				b.StartTimer()
				n, d := c.use(b, func(p string) dfs.File {
					f, err := app.FS.Open(path.Join("/bench/pack", p))
					require.NoError(b, err)
					return f
				})
				b.StopTimer()
				opens, took = opens+n, took+d
				time.Sleep(500 * time.Millisecond) // what was asked for ahead keeps arriving
				s := t.Stats()
				downloaded += s.BytesReadData.Int64()
				app.Close()
				b.StartTimer()
			}
			b.ReportMetric(float64(took.Milliseconds())/float64(opens), "ms/open")
			b.ReportMetric(float64(downloaded)/float64(b.N)/mib, "MiB-downloaded")
		})
	}
}

// storedZip is a .zip with content in it uncompressed.
func storedZip(tb testing.TB, name string, content []byte) []byte {
	tb.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
	require.NoError(tb, err)
	_, err = w.Write(content)
	require.NoError(tb, err)
	require.NoError(tb, zw.Close())
	return buf.Bytes()
}
