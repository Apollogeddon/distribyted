package testenv

import (
	"archive/zip"
	"bytes"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/Apollogeddon/distribyted/internal/media"
)

// Files of each format, made by ffmpeg, RAR, py7zr and Pillow, are read through a torrent as the
// apps for them would: testdata/formats/README.md says how they were made.
func TestFormats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	entries, err := os.ReadDir("testdata/formats")
	require.NoError(t, err)
	samples := map[string][]byte{}
	var files []PackFile
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join("testdata/formats", e.Name()))
		require.NoError(t, err)
		samples[e.Name()] = b
		files = append(files, PackFile{[]string{e.Name()}, b})
	}
	e := newKeepEnv(t)
	e.cache = 64 << 20
	e.start()
	e.app.Service.ShowArchivesAsFiles("plain")
	e.add("set", files)
	files[0].Content = append(bytes.Clone(files[0].Content), 0) // another torrent, not the same one twice
	e.addTo("plain", "set", files)
	open := func(t *testing.T, p string) dfs.File {
		t.Helper()
		f, err := e.app.FS.Open(p)
		require.NoError(t, err, p)
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	in := "/" + keepRoute + "/set/"

	archives := map[string]bool{
		"a.zip": true, "copy.zip": true, "bz.zip": false, "a.rar": true, "copy.rar": true, "split.part1.rar": true,
		"copysplit.part1.rar": true, "solid.part1.rar": true, "a.7z": true, "copy.7z": true, "cut.7z.001": true,
		// no one is asked for a password
		"locked.rar": false, "hidden.rar": false, "locked.7z": false,
	}

	t.Run("every file is itself", func(t *testing.T) {
		for name, want := range samples {
			p := "/plain/set/" + name
			if name == entries[0].Name() {
				continue
			}
			f := open(t, p)
			require.False(t, f.IsDir(), name)
			got, err := io.ReadAll(f)
			require.NoError(t, err, name)
			require.True(t, bytes.Equal(want, got), name)
			if _, ok := archives[name]; !ok {
				require.False(t, open(t, in+name).IsDir(), name)
			}
		}
	})

	t.Run("playing time", func(t *testing.T) {
		for _, name := range []string{
			"film.mkv", "film.mp4", "faststart.mp4", "film.webm", "film.mov", "film.avi", "film.ts", "film.m2ts", "film.wmv",
			"song.mp3", "song.flac", "song.m4a", "book.m4b", "song.ogg", "song.opus", "song.wav", "song.wma",
		} {
			f := open(t, in+name)
			d, ok := media.Duration(f, f.Size(), name)
			require.True(t, ok, name)
			require.InDelta(t, 5*time.Second, d, float64(200*time.Millisecond), "%s: %v", name, d)
		}
	})

	t.Run("archives", func(t *testing.T) {
		for name, readable := range archives {
			require.True(t, open(t, in+name).IsDir(), name)
			for _, entry := range []string{"game.bin", "notes.txt"} {
				f, err := e.app.FS.Open(in + name + "/" + entry)
				if !readable {
					if err == nil {
						_, err = io.ReadAll(f)
						_ = f.Close()
					}
					require.Error(t, err, "%s/%s", name, entry)
					continue
				}
				require.NoError(t, err, "%s/%s", name, entry)
				want, part := samples[entry], make([]byte, 700)
				_, err = f.ReadAt(part, 6000)
				require.NoError(t, err, "%s/%s", name, entry)
				require.True(t, bytes.Equal(want[6000:6700], part), "%s/%s from its middle", name, entry)
				got, err := io.ReadAll(f)
				require.NoError(t, err, "%s/%s", name, entry)
				require.True(t, bytes.Equal(want, got), "%s/%s", name, entry)
				require.NoError(t, f.Close())
			}
		}
	})

	t.Run("books, comics and photos", func(t *testing.T) {
		picture := func(r io.Reader, name string) {
			im, _, err := image.Decode(r)
			require.NoError(t, err, name)
			require.Equal(t, image.Rect(0, 0, 64, 48), im.Bounds(), name)
		}
		for _, name := range []string{"photo.jpg", "photo.png"} {
			picture(open(t, in+name), name)
		}
		for name, entry := range map[string]string{"comic.cbz": "002.png", "book.epub": "chapter1.xhtml"} {
			f := open(t, in+name)
			z, err := zip.NewReader(f, f.Size())
			require.NoError(t, err, name)
			r, err := z.Open(entry)
			require.NoError(t, err, name)
			if filepath.Ext(entry) == ".png" {
				picture(r, name)
			} else {
				_, err = io.Copy(io.Discard, r)
				require.NoError(t, err, name)
			}
			require.NoError(t, r.Close())
		}
	})
}
