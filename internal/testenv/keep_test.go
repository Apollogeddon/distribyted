package testenv

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	atorrent "github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

// Saving torrents to disk through torrents/setLocation, end to end: a real client and seeder on
// loopback, the piece cache as cmd/distribyted wires it, and requests as an app sends them.

const (
	keepPiece = 256 << 10
	keepRoute = "shows"
)

type keepEnv struct {
	t      *testing.T
	seeder *Seeder
	dir    string // the app's own
	folder string // where torrents may be saved
	free   atomic.Int64
	speed  int // bytes a second from the seeder, or 0 for unlimited
	cache  int64
	app    *TestApp
	routes map[string]string // where routes save to

	sync    func(*os.File) error
	written bool // whether free goes down as files are written
}

func newKeepEnv(t *testing.T) *keepEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	seeder, err := NewSeeder()
	require.NoError(t, err)
	t.Cleanup(seeder.Stop)
	e := &keepEnv{t: t, seeder: seeder, dir: t.TempDir(), folder: t.TempDir(), cache: 4 << 20}
	e.free.Store(1 << 40)
	return e
}

func (e *keepEnv) start() {
	e.t.Helper()
	app, err := NewTestAppKeep(e.dir, e.cache, dtorrent.KeepOptions{
		Folders: []string{e.folder},
		Never:   []string{e.dir},
		Routes:  e.routes,
		Sync:    e.sync,
		Free: func(string) (int64, bool) {
			n := e.free.Load()
			if e.written {
				for _, k := range e.app.Service.Keeps() {
					n -= k.Done
				}
			}
			return n, true
		},
	}, func(c *atorrent.Client) { c.AddDialer(ThrottledDialer{BytesPerSecond: e.speed}) })
	require.NoError(e.t, err)
	e.app = app
	e.t.Cleanup(e.stop)
}

func (e *keepEnv) stop() {
	if e.app != nil {
		e.app.Close()
		e.app = nil
	}
}

func (e *keepEnv) post(p string, form url.Values) (int, string) {
	e.t.Helper()
	client, err := e.app.HTTPClient()
	require.NoError(e.t, err)
	resp, err := client.PostForm("http://"+e.app.HTTPAddr+"/api/v2/torrents/"+p, form)
	require.NoError(e.t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(e.t, err)
	return resp.StatusCode, string(b)
}

func (e *keepEnv) get(p string, into any) {
	e.t.Helper()
	client, err := e.app.HTTPClient()
	require.NoError(e.t, err)
	resp, err := client.Get("http://" + e.app.HTTPAddr + "/api/v2/torrents/" + p)
	require.NoError(e.t, err)
	defer resp.Body.Close()
	require.Equal(e.t, http.StatusOK, resp.StatusCode)
	require.NoError(e.t, json.NewDecoder(resp.Body).Decode(into))
}

type keepInfo struct {
	State        string  `json:"state"`
	SavePath     string  `json:"save_path"`
	ContentPath  string  `json:"content_path"`
	Progress     float64 `json:"progress"`
	AmountLeft   int64   `json:"amount_left"`
	Size         int64   `json:"size"`
	TotalSize    int64   `json:"total_size"`
	Completed    int64   `json:"completed"`
	CompletionOn int64   `json:"completion_on"`
	RatioLimit   float64 `json:"ratio_limit"`
	Category     string  `json:"category"`
}

// info is what the API says of a torrent, or nothing while it isn't loaded yet.
func (e *keepEnv) info(hash string) keepInfo {
	e.t.Helper()
	var list []keepInfo
	e.get("info?hashes="+hash, &list)
	if len(list) == 0 {
		return keepInfo{}
	}
	return list[0]
}

// add seeds a pack and adds it to the app, returning its hash.
func (e *keepEnv) add(name string, files []PackFile) string {
	e.t.Helper()
	return e.addTo(keepRoute, name, files)
}

func (e *keepEnv) addTo(route, name string, files []PackFile) string {
	e.t.Helper()
	mi, err := e.seeder.AddPack(name, files, keepPiece)
	require.NoError(e.t, err)
	require.NoError(e.t, e.app.Service.AddTorrentMetaInfo(route, &mi))
	hash := mi.HashInfoBytes().HexString()
	e.connect(hash)
	return hash
}

// connect has the app find the seeder, again and again as announces do.
func (e *keepEnv) connect(hash string) {
	client, addr, done := e.app.Client, loopback(e.seeder.PeerAddr()), make(chan struct{})
	e.t.Cleanup(func() { close(done) })
	go func() {
		for {
			if t, ok := client.Torrent(metainfo.NewHashFromHex(hash)); ok {
				t.AddPeers([]atorrent.PeerInfo{{Addr: stringAddr(addr), Trusted: true}})
			}
			select {
			case <-done:
				return
			case <-client.Closed():
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
}

type stringAddr string

func (a stringAddr) String() string { return string(a) }

func (e *keepEnv) setLocation(hash, location string) {
	e.t.Helper()
	status, body := e.post("setLocation", url.Values{"hashes": {hash}, "location": {location}})
	require.Equal(e.t, http.StatusOK, status, body)
	require.Empty(e.t, body)
}

func (e *keepEnv) waitState(hash, state string) keepInfo {
	e.t.Helper()
	// not Eventually, whose goroutine a failed request would end without a word
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if i := e.info(hash); i.State == state {
			return i
		}
	}
	require.Failf(e.t, "never "+state, "%+v, %+v", e.info(hash), e.app.Service.Keeps()[hash])
	return keepInfo{}
}

// onDisk lists the files under the folder torrents are saved to.
func (e *keepEnv) onDisk() []string {
	e.t.Helper()
	out := []string{}
	require.NoError(e.t, filepath.WalkDir(e.folder, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(e.folder, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return err
	}))
	slices.Sort(out)
	return out
}

func (e *keepEnv) requireFile(name string, content []byte) {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.folder, filepath.FromSlash(name)))
	require.NoError(e.t, err)
	require.True(e.t, bytes.Equal(content, b), "%s isn't what the torrent holds", name)
}

func (e *keepEnv) requireStreams(p string, content []byte) {
	e.t.Helper()
	e.requireStreamsFrom(path.Join("/", keepRoute, p), content)
}

func (e *keepEnv) requireStreamsFrom(p string, content []byte) {
	e.t.Helper()
	f, err := e.app.FS.Open(p)
	require.NoError(e.t, err)
	defer f.Close()
	b := make([]byte, len(content))
	for off := 0; off < len(b); {
		n, err := f.ReadAt(b[off:min(off+128<<10, len(b))], int64(off))
		off += n
		if n == 0 {
			require.NoError(e.t, err)
		}
	}
	require.True(e.t, bytes.Equal(content, b), "%s doesn't stream as the torrent holds it", p)
}

// a pack whose files share pieces
func keepPack() (files []PackFile, e01, e02, note []byte) {
	e01, e02, note = randomContent(31, 5<<20+1000), randomContent(32, 3<<20+500), randomContent(33, 7000)
	return []PackFile{
		{Path: []string{"E01.mkv"}, Content: e01},
		{Path: []string{"E02.mkv"}, Content: e02},
		{Path: []string{"extra", "note.txt"}, Content: note},
		{Path: []string{"extra", "empty"}},
	}, e01, e02, note
}

func TestKeep_WritesTheChosenFilesAndStreamsFromThem(t *testing.T) {
	e := newKeepEnv(t)
	e.start()
	files, e01, e02, note := keepPack()
	hash := e.add("Pack", files)
	status, _ := e.post("filePrio", url.Values{"hash": {hash}, "id": {"1"}, "priority": {"0"}})
	require.Equal(t, http.StatusOK, status)

	e.setLocation(strings.ToUpper(hash), filepath.Join(e.folder, "tv", "new")+string(filepath.Separator))
	i := e.waitState(hash, "uploading")
	at := filepath.Join(e.folder, "tv", "new")
	require.Equal(t, at, i.SavePath)
	require.Equal(t, filepath.Join(at, "Pack"), i.ContentPath)
	require.InDelta(t, 1, i.Progress, 0)
	require.Zero(t, i.AmountLeft)
	require.Equal(t, int64(len(e01)+len(note)), i.Size, "of the files that weren't left out")
	require.Equal(t, int64(len(e01)+len(e02)+len(note)), i.TotalSize)
	require.InDelta(t, time.Now().Unix(), i.CompletionOn, 60)
	var props struct {
		SavePath string `json:"save_path"`
	}
	e.get("properties?hash="+hash, &props)
	require.Equal(t, at, props.SavePath)

	require.Equal(t, []string{"tv/new/Pack/E01.mkv", "tv/new/Pack/extra/empty", "tv/new/Pack/extra/note.txt"}, e.onDisk())
	e.requireFile("tv/new/Pack/E01.mkv", e01)
	e.requireFile("tv/new/Pack/extra/note.txt", note)

	// none of it went through the cache, and it all streams from the copy
	require.Zero(t, e.app.Pieces.Info().Filled)
	before := fetchedAll()
	e.requireStreams("Pack/E01.mkv", e01)
	e.requireStreams("Pack/extra/note.txt", note)
	require.Equal(t, before, fetchedAll(), "nothing is downloaded twice")
	// and so does what was left out
	e.requireStreams("Pack/E02.mkv", e02)

	// a file chosen later follows
	status, _ = e.post("filePrio", url.Values{"hash": {hash}, "id": {"1"}, "priority": {"1"}})
	require.Equal(t, http.StatusOK, status)
	require.Eventually(t, func() bool { return slices.Contains(e.onDisk(), "tv/new/Pack/E02.mkv") }, 20*time.Second, 20*time.Millisecond, "%+v", e.app.Service.Keeps())
	e.waitState(hash, "uploading")
	e.requireFile("tv/new/Pack/E02.mkv", e02)
	e.requireFile("tv/new/Pack/E01.mkv", e01)
}

func fetchedAll() (n int64) {
	for _, r := range dfs.Reasons() {
		n += fetched(r)
	}
	return n
}

func TestKeep_GoesOnAfterARestart(t *testing.T) {
	e := newKeepEnv(t)
	e.speed = 1 << 20
	e.start()
	content := randomContent(41, 12<<20)
	hash := e.add("Pack", []PackFile{{Path: []string{"E01.mkv"}, Content: content}})
	e.setLocation(hash, e.folder)
	require.Eventually(t, func() bool { return e.info(hash).Progress > 0.3 }, 60*time.Second, 10*time.Millisecond)
	i := e.info(hash)
	require.Equal(t, "moving", i.State)
	require.Equal(t, "/fuse/"+keepRoute, i.SavePath, "the old place until it's all there")
	require.Equal(t, i.Size-i.Completed, i.AmountLeft)
	require.Equal(t, int64(-1), i.CompletionOn)
	var files []struct{ Progress float64 }
	e.get("files?hash="+hash, &files)
	require.Greater(t, files[0].Progress, 0.3)
	require.Less(t, files[0].Progress, 1.0)
	for _, f := range e.onDisk() {
		require.True(t, strings.HasSuffix(f, ".part"), "%s has its real name already", f)
	}
	e.stop()

	// what's written isn't taken on trust
	parts := e.onDisk()
	require.Len(t, parts, 1)
	require.True(t, strings.HasSuffix(parts[0], ".part"), "it finished before it was stopped")
	part, err := os.OpenFile(filepath.Join(e.folder, filepath.FromSlash(parts[0])), os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = part.WriteAt([]byte("spoiled"), 100)
	require.NoError(t, err)
	require.NoError(t, part.Close())

	before := fetched(dfs.ReasonKeep)
	e.speed = 0
	e.start()
	require.GreaterOrEqual(t, e.app.Service.Keeps()[hash].Done, int64(len(content))*3/10)
	e.connect(hash)
	e.waitState(hash, "uploading")
	require.Equal(t, []string{"Pack/E01.mkv"}, e.onDisk())
	e.requireFile("Pack/E01.mkv", content)
	require.Less(t, fetched(dfs.ReasonKeep)-before, int64(len(content))*3/4, "it started over")

	// and once finished, it's still known, and streamed from, after another
	e.stop()
	e.seeder.Stop()
	e.start()
	i = e.waitState(hash, "uploading")
	require.Equal(t, e.folder, i.SavePath)
	e.requireStreams("Pack/E01.mkv", content)
}

func TestKeep_StopsWhenTheDiskFills(t *testing.T) {
	e := newKeepEnv(t)
	e.speed = 3 << 20
	e.start()
	content := randomContent(51, 8<<20)
	hash := e.add("Pack", []PackFile{{Path: []string{"E01.mkv"}, Content: content}})

	e.free.Store(1 << 30) // no more than what's to be left
	e.setLocation(hash, e.folder)
	e.waitState(hash, "error")
	require.Contains(t, e.app.Service.Keeps()[hash].Problem, "Not enough space")
	require.Empty(t, e.onDisk(), "nothing is written that won't fit")

	e.free.Store(1 << 40)
	e.setLocation(hash, e.folder)
	require.Eventually(t, func() bool { return e.info(hash).Progress > 0.1 }, 60*time.Second, 10*time.Millisecond)
	e.free.Store(1 << 20)
	i := e.waitState(hash, "error")
	require.Equal(t, "The disk is full", e.app.Service.Keeps()[hash].Problem)
	require.Greater(t, i.Progress, 0.1)
	var list []keepInfo
	e.get("info?filter=errored", &list)
	require.Len(t, list, 1)
	e.requireStreams("Pack/E01.mkv", content)

	e.free.Store(1 << 40)
	require.NoError(t, e.app.Service.RetryKeep(hash))
	e.waitState(hash, "uploading")
	e.requireFile("Pack/E01.mkv", content)
}

func TestKeep_RefusesHostilePaths(t *testing.T) {
	e := newKeepEnv(t)
	e.start()
	outside := filepath.Join(filepath.Dir(e.folder), "outside")
	for n, p := range [][]string{
		{"..", "..", "outside"},
		{"/etc", "outside"},
		{"a/../../../outside"},
		{`a\..\..\outside`},
		{"fine", "."},
	} {
		hash := e.add("Hostile", []PackFile{{Path: []string{"fine.mkv"}, Content: randomContent(uint64(60+n), 1000)}, {Path: p, Content: []byte("x")}})
		e.setLocation(hash, e.folder)
		e.waitState(hash, "error")
		require.Contains(t, e.app.Service.Keeps()[hash].Problem, "isn't safe")
	}
	mi := e.add("..", []PackFile{{Path: []string{"outside"}, Content: []byte("y")}})
	e.setLocation(mi, e.folder)
	e.waitState(mi, "error")
	require.Empty(t, e.onDisk())
	require.NoFileExists(t, outside)

	// a link on the disk leads nowhere outside either
	if runtime.GOOS != "windows" {
		elsewhere := t.TempDir()
		require.NoError(t, os.Symlink(elsewhere, filepath.Join(e.folder, "Pack")))
		require.NoError(t, os.Symlink(elsewhere, filepath.Join(e.folder, "way-out")))
		files, _, _, _ := keepPack()
		hash := e.add("Pack", files)
		e.setLocation(hash, e.folder)
		e.waitState(hash, "error")
		status, _ := e.post("setLocation", url.Values{"hashes": {hash}, "location": {filepath.Join(e.folder, "way-out", "x")}})
		require.Equal(t, http.StatusConflict, status)
		left, err := os.ReadDir(elsewhere)
		require.NoError(t, err)
		require.Empty(t, left)
	}
}

func TestKeep_NeverOverwritesAndDeletesOnlyItsOwn(t *testing.T) {
	e := newKeepEnv(t)
	e.start()
	files, e01, _, _ := keepPack()
	hash := e.add("Pack", files)
	mine := filepath.Join(e.folder, "Pack", "E01.mkv")
	require.NoError(t, os.MkdirAll(filepath.Dir(mine), 0o755))
	require.NoError(t, os.WriteFile(mine, []byte("mine"), 0o600))
	e.setLocation(hash, e.folder)
	e.waitState(hash, "error")
	require.Equal(t, "E01.mkv is already there", e.app.Service.Keeps()[hash].Problem)
	e.requireFile("Pack/E01.mkv", []byte("mine"))

	require.NoError(t, os.Remove(mine))
	e.setLocation(hash, e.folder)
	e.waitState(hash, "uploading")

	// moved on, from the copy alone
	e.seeder.Stop()
	e.setLocation(hash, filepath.Join(e.folder, "second"))
	require.Eventually(t, func() bool { return e.info(hash).SavePath == filepath.Join(e.folder, "second") }, 60*time.Second, 20*time.Millisecond)
	// the old files go once it's said to be there
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(e.folder, "Pack", "extra")); return os.IsNotExist(err) }, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"second/Pack/E01.mkv", "second/Pack/E02.mkv", "second/Pack/extra/empty", "second/Pack/extra/note.txt"}, e.onDisk())
	require.DirExists(t, filepath.Join(e.folder, "Pack"), "a folder that was there already stays")
	require.NoDirExists(t, filepath.Join(e.folder, "Pack", "extra"))
	e.requireFile("second/Pack/E01.mkv", e01)

	// what someone changed or added isn't its own
	require.NoError(t, os.WriteFile(filepath.Join(e.folder, "second", "Pack", "E02.mkv"), []byte("edited"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(e.folder, "second", "Pack", "subs.srt"), []byte("subs"), 0o600))
	status, _ := e.post("delete", url.Values{"hashes": {hash}, "deleteFiles": {"true"}})
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, []string{"second/Pack/E02.mkv", "second/Pack/subs.srt"}, e.onDisk())
	require.Empty(t, e.app.Service.Keeps())
}

func TestKeep_DeletingTheTorrentLeavesTheFiles(t *testing.T) {
	e := newKeepEnv(t)
	e.start()
	files, e01, _, _ := keepPack()
	hash := e.add("Pack", files)
	e.setLocation("all", e.folder)
	e.waitState(hash, "uploading")
	status, _ := e.post("delete", url.Values{"hashes": {hash}, "deleteFiles": {"false"}})
	require.Equal(t, http.StatusOK, status)
	require.Len(t, e.onDisk(), 4)
	e.requireFile("Pack/E01.mkv", e01)

	// added again, there's nothing left of the last time to go by
	other := e.add("Slow", []PackFile{{Path: []string{"E01.mkv"}, Content: randomContent(71, 2<<20)}})
	e.free.Store(1 << 30)
	e.setLocation(other, e.folder)
	e.waitState(other, "error")
	require.NoError(t, e.app.Service.StopKeep(other))
	require.Equal(t, "uploading", e.info(other).State)
	require.Equal(t, "/fuse/"+keepRoute, e.info(other).SavePath)
	require.Len(t, e.onDisk(), 4)
}

// A library has the files under names of its own, which are never touched.
func TestKeep_LeavesTheLibraryItsOwnCopy(t *testing.T) {
	for name, remove := range map[string]func(e *keepEnv, hash string){
		"deleted with its files": func(e *keepEnv, hash string) {
			status, _ := e.post("delete", url.Values{"hashes": {hash}, "deleteFiles": {"true"}})
			require.Equal(t, http.StatusOK, status)
		},
		"its last link deleted": func(e *keepEnv, hash string) { require.NoError(t, e.app.Service.RemoveUnlinked(hash)) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newKeepEnv(t)
			e.start()
			files, e01, _, _ := keepPack()
			hash := e.add("Pack", files)
			e.setLocation(hash, e.folder)
			e.waitState(hash, "uploading")
			library := filepath.Join(filepath.Dir(e.folder), "library")
			require.NoError(t, os.MkdirAll(library, 0o755))
			linked, copied := filepath.Join(library, "linked.mkv"), filepath.Join(library, "copied.mkv")
			if err := os.Link(filepath.Join(e.folder, "Pack", "E01.mkv"), linked); err != nil {
				t.Skip("no hard links here:", err)
			}
			second, err := os.ReadFile(filepath.Join(e.folder, "Pack", "E02.mkv"))
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(copied, second, 0o600))

			remove(e, hash)
			require.NoFileExists(t, filepath.Join(e.folder, "Pack", "E01.mkv"))
			for file, want := range map[string][]byte{linked: e01, copied: second} {
				got, err := os.ReadFile(file)
				require.NoError(t, err)
				require.True(t, bytes.Equal(want, got), file)
			}
			left := []string{}
			if name == "its last link deleted" {
				left = []string{"Pack/E02.mkv", "Pack/extra/empty", "Pack/extra/note.txt"} // the only ones of those, for all it knows
			}
			require.ElementsMatch(t, left, e.onDisk())
		})
	}
}

func TestKeep_AnswersAsQBittorrentDoes(t *testing.T) {
	e := newKeepEnv(t)
	e.start()
	files, _, _, _ := keepPack()
	hash := e.add("Pack", files)
	file := filepath.Join(e.folder, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	unknown := strings.Repeat("ab", 20)
	for _, c := range []struct {
		name   string
		form   url.Values
		status int
		says   string
	}{
		{"nothing", url.Values{}, 400, "hashes, location"},
		{"no location", url.Values{"hashes": {hash}}, 400, "location"},
		{"no hashes", url.Values{"location": {e.folder}}, 400, "hashes"},
		{"empty location", url.Values{"hashes": {hash}, "location": {"  "}}, 400, "Save path cannot be empty"},
		{"beneath a file", url.Values{"hashes": {hash}, "location": {filepath.Join(file, "x")}}, 409, "Cannot make save path"},
		{"not a folder that's listed", url.Values{"hashes": {hash}, "location": {filepath.Dir(e.folder)}}, 403, "save_folders"},
		{"above, by way of one that is", url.Values{"hashes": {hash}, "location": {e.folder + "/../x"}}, 403, "save_folders"},
		{"relative", url.Values{"hashes": {hash}, "location": {"x"}}, 403, "absolute"},
		{"distribyted's own", url.Values{"hashes": {hash}, "location": {filepath.Join(e.dir, "x")}}, 403, "own"},
		{"a torrent that isn't here", url.Values{"hashes": {unknown}, "location": {e.folder}}, 200, ""},
		{"no torrent", url.Values{"hashes": {""}, "location": {e.folder}}, 200, ""},
	} {
		status, body := e.post("setLocation", c.form)
		require.Equal(t, c.status, status, "%s: %s", c.name, body)
		require.Contains(t, body, c.says, c.name)
	}
	require.Empty(t, e.app.Service.Keeps())
	require.Equal(t, []string{"file"}, e.onDisk())

	if os.Getuid() > 0 { // root can write anywhere
		shut := filepath.Join(e.folder, "shut")
		require.NoError(t, os.Mkdir(shut, 0o500))
		status, body := e.post("setLocation", url.Values{"hashes": {hash}, "location": {shut}})
		require.Equal(t, http.StatusForbidden, status)
		require.Contains(t, body, "Cannot write to directory")
	}
}

// Someone watches one torrent, over a line that's little faster than what they watch, while
// another is saved to disk.
func TestKeep_YieldsToPlayback(t *testing.T) {
	e := newKeepEnv(t)
	e.cache = 32 << 20
	e.speed = 8 << 20
	e.start()
	film := randomContent(81, 24<<20)
	watched := e.add("Film", []PackFile{{Path: []string{"film.mkv"}, Content: film}})
	other := randomContent(82, 40<<20)
	saved := e.add("Pack", []PackFile{{Path: []string{"E01.mkv"}, Content: other}})

	f, err := e.app.FS.Open(path.Join("/", keepRoute, "Film", "film.mkv"))
	require.NoError(t, err)
	b := make([]byte, 128<<10)
	_, err = f.ReadAt(b, 0)
	require.NoError(t, err)
	e.setLocation(saved, e.folder)

	// while they're short of what they need next, the copy waits
	hungryFor, asked := 0, int64(0)
	for off := int64(0); off < int64(len(film)); off += int64(len(b)) {
		_, hungry := dfs.Playback()
		before := fetched(dfs.ReasonKeep)
		start := time.Now()
		n, err := f.ReadAt(b, off)
		require.True(t, n == len(b) || err == nil || off+int64(n) == int64(len(film)), "%v", err)
		require.True(t, bytes.Equal(b[:n], film[off:off+int64(n)]))
		require.Less(t, time.Since(start), 5*time.Second, "play stopped at %d", off)
		if hungry {
			hungryFor++
			asked += fetched(dfs.ReasonKeep) - before
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.NoError(t, f.Close())
	t.Logf("hungry at %d reads, %d KiB saved in them; %d KiB saved in all", hungryFor, asked>>10, fetched(dfs.ReasonKeep)>>10)
	require.LessOrEqual(t, asked, int64(8*keepPiece), "it goes on fetching for the copy while play is short of data")

	i := e.waitState(saved, "uploading")
	require.Zero(t, i.AmountLeft)
	e.requireFile("Pack/E01.mkv", other)
	// everything watched is still in the cache, and nothing else is
	tm, ok := e.app.Service.Torrent(watched)
	require.True(t, ok)
	u := dtorrent.GetCacheUsage(e.app.Pieces, map[string]dfs.Torrent{watched: tm})
	require.Len(t, u.Torrents, 1)
	require.Equal(t, int64(len(film)), u.Torrents[0].Bytes)
	require.Zero(t, u.OtherBytes)
}

// The torrent being saved is the one that's watched.
func TestKeep_StreamsWhileItSaves(t *testing.T) {
	e := newKeepEnv(t)
	e.speed = 6 << 20
	e.start()
	film := randomContent(91, 20<<20)
	hash := e.add("Film", []PackFile{{Path: []string{"film.mkv"}, Content: film}})
	before := fetchedAll()
	e.setLocation(hash, e.folder)
	e.requireStreams("Film/film.mkv", film)
	t.Logf("%d KiB downloaded once streamed", (fetchedAll()-before)>>10)
	e.waitState(hash, "uploading")
	e.requireFile("Film/film.mkv", film)
	require.LessOrEqual(t, fetchedAll()-before, int64(len(film))*12/10, "it was downloaded about once")
}

// What was saved for good stays so, whatever becomes of a later change to it.
func TestKeep_NeverLosesWhatWasSaved(t *testing.T) {
	e := newKeepEnv(t)
	e.start()
	files, e01, e02, _ := keepPack()
	hash := e.add("Pack", files)
	prio := func(id, p string) {
		status, _ := e.post("filePrio", url.Values{"hash": {hash}, "id": {id}, "priority": {p}})
		require.Equal(t, http.StatusOK, status)
	}
	prio("1|2|3", "0")
	e.setLocation(hash, e.folder)
	e.waitState(hash, "uploading")

	// another file is chosen, which there's no room for, and given up on
	e.free.Store(1 << 20)
	prio("1", "1")
	e.waitState(hash, "error")
	require.NoError(t, e.app.Service.StopKeep(hash))
	require.Equal(t, "uploading", e.info(hash).State)
	require.Equal(t, []string{"Pack/E01.mkv"}, e.onDisk())
	e.requireFile("Pack/E01.mkv", e01)

	// or it's moved instead, with that file, and one that's been left out since
	prio("0", "0")
	prio("1", "0")
	prio("1", "1")
	e.waitState(hash, "error")
	e.setLocation(hash, filepath.Join(e.folder, "new"))
	e.waitState(hash, "error")
	require.Equal(t, []string{"Pack/E01.mkv"}, e.onDisk(), "the old copy stays until the new one is done")
	e.free.Store(1 << 40)
	require.NoError(t, e.app.Service.RetryKeep(hash))
	e.waitState(hash, "uploading")
	require.Equal(t, []string{"new/Pack/E01.mkv", "new/Pack/E02.mkv"}, e.onDisk())
	e.requireFile("new/Pack/E01.mkv", e01)
	e.requireFile("new/Pack/E02.mkv", e02)
}

// A torrent named after distribyted's own folder, beside where it's saved, doesn't get into it.
func TestKeep_StaysOutOfItsOwnFolders(t *testing.T) {
	e := newKeepEnv(t)
	e.dir = filepath.Join(e.folder, "metadata")
	require.NoError(t, os.Mkdir(e.dir, 0o755))
	e.start()
	hash := e.add("metadata", []PackFile{{Path: []string{"planted"}, Content: randomContent(61, 1000)}})
	e.setLocation(hash, e.folder)
	e.waitState(hash, "error")
	require.Contains(t, e.app.Service.Keeps()[hash].Problem, "distribyted's own folder")
	require.NoFileExists(t, filepath.Join(e.dir, "planted"))
}

func TestKeep_StopsWhenPutBack(t *testing.T) {
	e := newKeepEnv(t)
	e.speed = 2 << 20
	e.start()
	content := randomContent(91, 8<<20)
	hash := e.add("Pack", []PackFile{{Path: []string{"E01.mkv"}, Content: content}})
	before := e.waitState(hash, "uploading").SavePath
	e.setLocation(hash, before)
	require.Empty(t, e.app.Service.Keeps(), "it's there already")

	e.setLocation(hash, e.folder)
	require.Eventually(t, func() bool { return e.info(hash).Progress > 0.1 }, 60*time.Second, 10*time.Millisecond)
	status, _ := e.post("setLocation", url.Values{"hashes": {hash}, "location": {before + "-other"}})
	require.Equal(t, http.StatusForbidden, status)
	require.Len(t, e.app.Service.Keeps(), 1)

	e.setLocation(hash, before)
	require.Empty(t, e.app.Service.Keeps())
	require.Equal(t, before, e.waitState(hash, "uploading").SavePath)
	require.Empty(t, e.onDisk())
	e.requireStreams("Pack/E01.mkv", content)

	e.setLocation(hash, e.folder)
	require.Eventually(t, func() bool { return e.info(hash).SavePath == e.folder }, 60*time.Second, 20*time.Millisecond)
	status, body := e.post("setLocation", url.Values{"hashes": {hash}, "location": {before}})
	require.Equal(t, http.StatusConflict, status)
	require.Contains(t, body, "saved to disk already")
	e.requireFile("Pack/E01.mkv", content)
}
