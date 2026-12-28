package testenv

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

// A route with a save_folder is a download client's category: what's added to it is saved to disk, and
// done once it's all there.

const saveRoute = "downloads"

func newSaveEnv(t *testing.T) *keepEnv {
	t.Helper()
	e := newKeepEnv(t)
	e.routes = map[string]string{saveRoute: filepath.Join(e.folder, "done")}
	return e
}

func (e *keepEnv) in(category string) []keepInfo {
	e.t.Helper()
	var list []keepInfo
	e.get("info?category="+category, &list)
	return list
}

func (e *keepEnv) film(route, name string, seed uint64, size int) (hash string, content []byte) {
	e.t.Helper()
	content = randomContent(seed, size)
	return e.addTo(route, name, []PackFile{{Path: []string{"film.mkv"}, Content: content}}), content
}

func TestSaveRoute_IsADownloadUntilItsAllThere(t *testing.T) {
	e := newSaveEnv(t)
	e.speed = 4 << 20
	e.start()
	hash, film := e.film(saveRoute, "Film", 101, 6<<20)
	folder := e.routes[saveRoute]

	saw := false
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		i := e.info(hash)
		require.Equal(t, folder, i.SavePath, "never the mount's")
		require.Equal(t, filepath.Join(folder, "Film"), i.ContentPath)
		if i.State == "pausedUP" {
			break
		}
		saw = true
		require.Contains(t, []string{"queuedDL", "stalledDL", "downloading"}, i.State)
		require.Equal(t, int64(-1), i.CompletionOn)
		require.InDelta(t, -2, i.RatioLimit, 0)
		require.NoFileExists(t, filepath.Join(folder, "Film", "film.mkv"), "not under its name before it's whole")
	}
	require.True(t, saw)
	i := e.waitState(hash, "pausedUP")
	require.Zero(t, i.AmountLeft)
	require.InDelta(t, 0, i.RatioLimit, 0, "so that it's removed once it's imported")
	e.requireFile("done/Film/film.mkv", film)

	// imported and removed, as Radarr and Sonarr do
	library := filepath.Join(filepath.Dir(e.folder), "library.mkv")
	require.NoError(t, os.Link(filepath.Join(folder, "Film", "film.mkv"), library))
	status, _ := e.post("delete", url.Values{"hashes": {hash}, "deleteFiles": {"true"}})
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, e.in(saveRoute))
	require.Empty(t, e.onDisk())
	got, err := os.ReadFile(library)
	require.NoError(t, err)
	require.Equal(t, film, got)
}

func TestSaveRoute_CategoryIsWhereItSaves(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	var cats map[string]struct {
		SavePath string `json:"savePath"`
	}
	e.get("categories", &cats)
	require.Equal(t, e.routes[saveRoute], cats[saveRoute].SavePath)
}

// It never streams instead: without its folder, the download is refused.
func TestSaveRoute_RefusesWithoutItsFolder(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	require.NoError(t, os.RemoveAll(e.folder))
	mi, err := e.seeder.AddPack("Film", []PackFile{{Path: []string{"film.mkv"}, Content: randomContent(102, 1<<20)}}, keepPiece)
	require.NoError(t, err)
	require.ErrorIs(t, e.app.Service.AddTorrentMetaInfo(saveRoute, &mi), dtorrent.ErrSaveMake)
	magnet, err := mi.MagnetV2()
	require.NoError(t, err)
	require.ErrorIs(t, e.app.Service.AddMagnet(saveRoute, magnet.String()), dtorrent.ErrSaveMake)
	require.Empty(t, e.in(saveRoute))
	require.Empty(t, e.app.Service.Keeps())
	require.NoDirExists(t, e.folder)
	require.NoError(t, e.app.Service.AddTorrentMetaInfo(keepRoute, &mi), "a route that streams doesn't need it")
	require.Equal(t, "uploading", e.info(mi.HashInfoBytes().HexString()).State)
}

// Files an app has moved into its library aren't fetched again, nor is what streamed before the route
// saved its torrents.
func TestSaveRoute_ARestartDownloadsNothing(t *testing.T) {
	e := newSaveEnv(t)
	routes := e.routes
	e.routes = nil
	e.start()
	stream, _ := e.film(saveRoute, "Older", 103, 2<<20)
	e.waitState(stream, "uploading")
	e.stop()

	e.routes = routes
	e.start()
	hash, _ := e.film(saveRoute, "Film", 104, 2<<20)
	e.waitState(hash, "pausedUP")
	require.NoError(t, os.Rename(filepath.Join(e.folder, "done", "Film", "film.mkv"), filepath.Join(filepath.Dir(e.folder), "moved.mkv")))
	e.stop()

	before := fetchedAll()
	e.start()
	e.connect(hash)
	e.connect(stream)
	e.waitState(hash, "pausedUP")
	e.waitState(stream, "uploading")
	time.Sleep(4 * time.Second)
	require.Equal(t, before, fetchedAll())
	require.Equal(t, "pausedUP", e.info(hash).State)
	require.Empty(t, e.onDisk())
}

func TestSaveRoute_GoesOnAfterARestart(t *testing.T) {
	e := newSaveEnv(t)
	e.speed = 2 << 20
	e.start()
	hash, film := e.film(saveRoute, "Film", 105, 6<<20)
	for end := time.Now().Add(60 * time.Second); e.info(hash).Completed < 1<<20; time.Sleep(20 * time.Millisecond) {
		require.True(t, time.Now().Before(end), "nothing was written")
	}
	e.stop()
	e.speed = 0
	e.start()
	e.connect(hash)
	require.NotEqual(t, "uploading", e.info(hash).State)
	e.waitState(hash, "pausedUP")
	e.requireFile("done/Film/film.mkv", film)
}

// The same torrent can stream in one route and be saved in another, and removing either leaves the other.
func TestSaveRoute_BesideTheSameStream(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	hash, film := e.film(keepRoute, "Film", 106, 3<<20)
	require.Equal(t, "uploading", e.info(hash).State)
	mi, err := e.seeder.AddPack("Film", []PackFile{{Path: []string{"film.mkv"}, Content: film}}, keepPiece)
	require.NoError(t, err)
	save := func() {
		require.NoError(t, e.app.Service.AddTorrentMetaInfo(saveRoute, &mi))
		for end := time.Now().Add(30 * time.Second); e.in(saveRoute)[0].State != "pausedUP"; time.Sleep(20 * time.Millisecond) {
			require.True(t, time.Now().Before(end), "%+v", e.in(saveRoute))
		}
		e.requireFile("done/Film/film.mkv", film)
	}

	save()
	status, _ := e.post("delete", url.Values{"hashes": {hash}, "deleteFiles": {"true"}})
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, e.in(saveRoute))
	require.Empty(t, e.onDisk())
	require.Equal(t, "uploading", e.info(hash).State)
	e.requireStreams("Film/film.mkv", film)

	save()
	require.NoError(t, e.app.Service.RemoveUnlinked(hash), "the stream's last link is deleted")
	require.Empty(t, e.in(keepRoute))
	require.Len(t, e.in(saveRoute), 1)
	e.requireFile("done/Film/film.mkv", film)
}

// Several at once share the space there is, rather than each counting on all of it.
func TestSaveRoute_SeveralShareTheSpace(t *testing.T) {
	e := newSaveEnv(t)
	e.speed = 2 << 20
	e.cache = 16 << 20
	const size = 5 << 20
	e.written = true
	e.free.Store(1<<30 + 2*size + size/2) // room for two, and what's always left free
	e.start()
	var hashes []string
	for i, name := range []string{"One", "Two", "Three"} {
		h, _ := e.film(saveRoute, name, uint64(110+i), size)
		hashes = append(hashes, h)
	}
	together := 0
	states := map[string]int{}
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		clear(states)
		for _, h := range hashes {
			states[e.info(h).State]++
		}
		together = max(together, states["downloading"])
		if states["pausedUP"]+states["error"] == 3 {
			break
		}
	}
	require.Equal(t, map[string]int{"pausedUP": 2, "error": 1}, states)
	require.GreaterOrEqual(t, together, 2, "side by side")
	for _, h := range hashes {
		if i := e.info(h); i.State == "error" {
			require.Zero(t, i.Progress, "turned away before it wrote anything")
		}
	}
}

func TestSaveRoute_StopsOnlyByRemoving(t *testing.T) {
	e := newSaveEnv(t)
	e.speed = 1 << 20
	e.start()
	hash, _ := e.film(saveRoute, "Film", 120, 8<<20)
	require.ErrorIs(t, e.app.Service.StopKeep(hash), dtorrent.ErrSaveRoute)
	status, _ := e.post("setLocation", url.Values{"hashes": {hash}, "location": {"/fuse/" + saveRoute}})
	require.Equal(t, http.StatusConflict, status)
	status, _ = e.post("delete", url.Values{"hashes": {hash}, "deleteFiles": {"false"}})
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, e.onDisk(), "nothing unfinished is left")
	require.Empty(t, e.app.Service.Keeps())
}

func TestSaveRoute_GoesOnOnceThereIsRoom(t *testing.T) {
	e := newSaveEnv(t)
	e.speed = 3 << 20
	e.start()
	hash, content := e.film(saveRoute, "Film", 130, 8<<20)
	require.Eventually(t, func() bool { return e.info(hash).Progress > 0.1 }, 60*time.Second, 10*time.Millisecond)
	e.free.Store(1 << 20)
	e.waitState(hash, "error")

	e.free.Store(1 << 30) // some, but not enough to finish and leave what's always left
	time.Sleep(12 * time.Second)
	require.Equal(t, "error", e.info(hash).State)

	e.free.Store(1 << 40)
	e.waitState(hash, "pausedUP")
	e.requireFile("done/Film/film.mkv", content)
}

// With all of it written, it's still to be read back and named, which apps mustn't take for finished.
func TestSaveRoute_IsntCompleteBeforeItsFilesAreThere(t *testing.T) {
	e := newSaveEnv(t)
	e.cache = 64 << 20
	e.start()
	hash, film := e.film(saveRoute, "Film", 141, 48<<20)
	name := filepath.Join(e.routes[saveRoute], "Film", "film.mkv")
	for end := time.Now().Add(60 * time.Second); ; {
		require.True(t, time.Now().Before(end))
		i := e.info(hash)
		var files []struct{ Progress float64 }
		e.get("files?hash="+hash, &files)
		if i.State == "pausedUP" {
			break
		}
		if i.Progress >= 1 || i.AmountLeft == 0 || files[0].Progress >= 1 {
			require.FileExists(t, name, "%+v", i)
		}
	}
	require.FileExists(t, name)
	e.requireFile("done/Film/film.mkv", film)
}
