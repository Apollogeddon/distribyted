package testenv

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/torrent/loader"
)

// Every route that saves can do so to one folder, which setLocation may be given too. What's there is
// then told apart by who it was saved for.

const otherRoute = "downloads-4k"

// newSharedEnv has two routes that save to one folder.
func newSharedEnv(t *testing.T) *keepEnv {
	t.Helper()
	e := newSaveEnv(t)
	e.routes[otherRoute] = e.routes[saveRoute]
	return e
}

// again adds a torrent that's here already to another route.
func (e *keepEnv) again(route, name string, content []byte) {
	e.t.Helper()
	mi, err := e.seeder.AddPack(name, []PackFile{{Path: []string{"film.mkv"}, Content: content}}, keepPiece)
	require.NoError(e.t, err)
	require.NoError(e.t, e.app.Service.AddTorrentMetaInfo(route, &mi))
}

func (e *keepEnv) waitIn(route, state string) keepInfo {
	e.t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if l := e.in(route); len(l) == 1 && l[0].State == state {
			return l[0]
		}
	}
	require.Failf(e.t, "never "+state, "%+v, %+v", e.in(route), e.app.Service.Keeps())
	return keepInfo{}
}

// editRecords changes what's recorded of each torrent that's saved, once stopped, and returns how many
// there are.
func (e *keepEnv) editRecords(edit func(map[string]json.RawMessage)) int {
	e.t.Helper()
	db, err := loader.NewDB(filepath.Join(e.dir, "magnetdb"))
	require.NoError(e.t, err)
	records, err := db.ListKeeps()
	require.NoError(e.t, err)
	for h, b := range records {
		var r map[string]json.RawMessage
		require.NoError(e.t, json.Unmarshal(b, &r))
		edit(r)
		b, err = json.Marshal(r)
		require.NoError(e.t, err)
		require.NoError(e.t, db.SaveKeep(h, b))
	}
	require.NoError(e.t, db.Close())
	return len(records)
}

// removeAs deletes a torrent with its files as an app that has its downloads in one category does.
func (e *keepEnv) removeAs(category, hash string) {
	e.t.Helper()
	ours := e.app.httpClient
	e.app.httpClient = nil // it has a session of its own
	client, err := e.app.HTTPClient()
	e.app.httpClient = ours
	require.NoError(e.t, err)
	base := "http://" + e.app.HTTPAddr + "/api/v2/torrents/"
	resp, err := client.Get(base + "info?category=" + category)
	require.NoError(e.t, err)
	require.NoError(e.t, resp.Body.Close())
	resp, err = client.PostForm(base+"delete", url.Values{"hashes": {hash}, "deleteFiles": {"true"}})
	require.NoError(e.t, err)
	require.NoError(e.t, resp.Body.Close())
	require.Equal(e.t, http.StatusOK, resp.StatusCode)
}

func TestSaveShared_ARouteLeavesTheOthersItsFiles(t *testing.T) {
	for name, remove := range map[string]func(e *keepEnv, route, hash string){
		"through the API": func(e *keepEnv, route, hash string) { e.removeAs(route, hash) },
		"from its route": func(e *keepEnv, route, hash string) {
			require.NoError(e.t, e.app.Service.RemoveFromHash(route, hash))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSharedEnv(t)
			e.start()
			hash, film := e.film(saveRoute, "Film", 301, 2<<20)
			require.InDelta(t, 0, e.waitIn(saveRoute, "pausedUP").RatioLimit, 0)
			before := fetchedAll()
			e.again(otherRoute, "Film", film)
			for _, r := range []string{saveRoute, otherRoute} {
				i := e.waitIn(r, "pausedUP")
				require.Equal(t, e.routes[r], i.SavePath)
				require.InDelta(t, -2, i.RatioLimit, 0, "neither may move it away from the other")
			}
			require.Equal(t, before, fetchedAll())

			remove(e, saveRoute, hash)
			require.Empty(t, e.in(saveRoute))
			require.InDelta(t, 0, e.waitIn(otherRoute, "pausedUP").RatioLimit, 0, "it's the other's alone now")
			e.requireFile("done/Film/film.mkv", film)

			// which is still known after a restart
			e.stop()
			e.start()
			require.InDelta(t, 0, e.waitIn(otherRoute, "pausedUP").RatioLimit, 0)
			e.removeAs(otherRoute, hash)
			require.Empty(t, e.in(otherRoute))
			require.Empty(t, e.onDisk())
			require.Empty(t, e.app.Service.Keeps())
		})
	}
}

// One route's app can be done with a torrent before the other's is saved.
func TestSaveShared_GoesOnForTheOther(t *testing.T) {
	e := newSharedEnv(t)
	e.speed = 2 << 20
	e.start()
	hash, film := e.film(saveRoute, "Film", 302, 6<<20)
	e.again(otherRoute, "Film", film)
	e.removeAs(saveRoute, hash)
	require.Empty(t, e.in(saveRoute))
	e.waitIn(otherRoute, "pausedUP")
	e.requireFile("done/Film/film.mkv", film)
}

func TestSaveShared_WhatWasSavedForGoodStays(t *testing.T) {
	for name, save := range map[string]func(e *keepEnv, hash string, film []byte){
		"saved, then downloaded": func(e *keepEnv, hash string, film []byte) {
			e.setLocation(hash, e.routes[saveRoute])
			e.waitState(hash, "uploading")
			e.again(saveRoute, "Film", film)
		},
		"downloaded, then saved": func(e *keepEnv, hash string, film []byte) {
			e.again(saveRoute, "Film", film)
			e.waitIn(saveRoute, "pausedUP")
			e.setLocation(hash, e.routes[saveRoute])
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSharedEnv(t)
			e.start()
			hash, film := e.film(keepRoute, "Film", 303, 2<<20)
			save(e, hash, film)
			i := e.waitIn(saveRoute, "pausedUP")
			require.InDelta(t, -2, i.RatioLimit, 0, "it isn't to be moved away")
			before := fetchedAll()

			e.stop()
			e.start()
			e.waitIn(saveRoute, "pausedUP")
			e.removeAs(saveRoute, hash)
			require.Empty(t, e.in(saveRoute))
			e.requireFile("done/Film/film.mkv", film)
			i = e.waitState(hash, "uploading")
			require.Equal(t, e.routes[saveRoute], i.SavePath)
			e.requireStreams("Film/film.mkv", film)
			require.Equal(t, before, fetchedAll())

			// with its last route, it goes as it's asked to
			e.post("delete", url.Values{"hashes": {hash}, "deleteFiles": {"true"}})
			require.Empty(t, e.onDisk())
		})
	}
}

// Saved for good in another folder, it's used from there: neither moved nor saved twice.
func TestSaveShared_SavedElsewhere(t *testing.T) {
	e := newSharedEnv(t)
	e.start()
	hash, film := e.film(keepRoute, "Film", 304, 2<<20)
	library := filepath.Join(e.folder, "library")
	e.setLocation(hash, library)
	e.waitState(hash, "uploading")
	before := fetchedAll()
	e.again(saveRoute, "Film", film)
	i := e.waitIn(saveRoute, "pausedUP")
	require.Equal(t, []string{library, filepath.Join(library, "Film")}, []string{i.SavePath, i.ContentPath})
	require.InDelta(t, -2, i.RatioLimit, 0)
	require.Equal(t, before, fetchedAll())
	require.Equal(t, []string{"library/Film/film.mkv"}, e.onDisk())
	e.removeAs(saveRoute, hash)
	e.requireFile("library/Film/film.mkv", film)
	require.Equal(t, library, e.waitState(hash, "uploading").SavePath)
}

// A record from 1.9.0, before owners were kept, goes by its folder, as it did then.
func TestSaveShared_RecordsWithoutOwners(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	hash, _ := e.film(saveRoute, "Film", 305, 2<<20)
	e.waitIn(saveRoute, "pausedUP")
	good, kept := e.film(keepRoute, "Other", 306, 1<<20)
	e.setLocation(good, filepath.Join(e.folder, "library"))
	e.waitState(good, "uploading")
	e.stop()

	require.Equal(t, 2, e.editRecords(func(r map[string]json.RawMessage) {
		require.Contains(t, r, "owners")
		delete(r, "owners")
		r["copy"] = regexp.MustCompile(`,"inode":\d+`).ReplaceAll(r["copy"], nil) // nor were these
	}))

	e.start()
	require.InDelta(t, 0, e.waitIn(saveRoute, "pausedUP").RatioLimit, 0)
	e.waitState(good, "uploading")
	e.removeAs(saveRoute, hash)
	require.Equal(t, []string{"library/Other/film.mkv"}, e.onDisk())
	// one that's downloaded too from now on is still kept for good
	e.again(saveRoute, "Other", kept)
	require.InDelta(t, -2, e.waitIn(saveRoute, "pausedUP").RatioLimit, 0)
	e.removeAs(saveRoute, good)
	e.requireFile("library/Other/film.mkv", kept)
	_, err := os.Stat(filepath.Join(e.folder, "done", "Film"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// Two torrents can hold files of the same name. The second waits for the first's to go, as nobody
// would try it again.
func TestSaveShared_TheSameNameTwice(t *testing.T) {
	e := newSharedEnv(t)
	e.start()
	a, first := e.film(saveRoute, "Film", 311, 1<<20)
	e.waitIn(saveRoute, "pausedUP")
	b, second := e.film(otherRoute, "Film", 312, 1<<20)
	e.waitIn(otherRoute, "error")
	require.Equal(t, "film.mkv is already there", e.app.Service.Keeps()[b].Problem)
	e.requireFile("done/Film/film.mkv", first)

	e.removeAs(saveRoute, a)
	e.waitIn(otherRoute, "pausedUP")
	e.requireFile("done/Film/film.mkv", second)
	e.removeAs(otherRoute, b)
	require.Empty(t, e.onDisk())
}

// Deleted without its files and added again, a torrent has them already, but they aren't distribyted's
// to delete or have moved any longer.
func TestSaveShared_FilesThatAreThereAlready(t *testing.T) {
	e := newSharedEnv(t)
	e.start()
	pack, e01, e02, _ := keepPack()
	hash := e.addTo(saveRoute, "Pack", pack)
	e.waitIn(saveRoute, "pausedUP")
	files := e.onDisk()
	again := func() {
		status, _ := e.post("delete", url.Values{"hashes": {hash}, "deleteFiles": {"false"}})
		require.Equal(t, http.StatusOK, status)
		require.Empty(t, e.app.Service.Keeps())
		require.Equal(t, hash, e.addTo(saveRoute, "Pack", pack))
	}
	again()
	require.InDelta(t, -2, e.waitIn(saveRoute, "pausedUP").RatioLimit, 0)
	require.Equal(t, files, e.onDisk())
	// it's read from there, also after a restart
	e.stop()
	e.start()
	e.connect(hash)
	e.waitIn(saveRoute, "pausedUP")
	before := fetchedAll()
	b := make([]byte, len(e01))
	f, err := e.app.FS.Open("/" + saveRoute + "/Pack/E01.mkv")
	require.NoError(t, err)
	for off := 0; off < len(b); {
		n, err := f.ReadAt(b[off:], int64(off))
		require.True(t, n > 0, "%v", err)
		off += n
	}
	require.NoError(t, f.Close())
	require.Equal(t, e01, b)
	require.Equal(t, before, fetchedAll())
	e.removeAs(saveRoute, hash)
	require.Equal(t, files, e.onDisk())

	// one that differs by a byte is someone else's, and stays as it is
	e02[len(e02)-1]++
	changed := filepath.Join(e.folder, "done", "Pack", "E02.mkv")
	require.NoError(t, os.WriteFile(changed, e02, 0o600))
	e02[len(e02)-1]--
	mine, err := os.ReadFile(changed)
	require.NoError(t, err)
	e.addTo(saveRoute, "Pack", pack)
	e.waitIn(saveRoute, "error")
	require.Contains(t, e.app.Service.Keeps()[hash].Problem, "is already there")
	e.removeAs(saveRoute, hash)
	require.Equal(t, files, e.onDisk())
	e.requireFile("done/Pack/E02.mkv", mine)
}
