package testenv

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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

// A record from before owners were kept goes by its folder, as it did then.
func TestSaveShared_RecordsWithoutOwners(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	hash, _ := e.film(saveRoute, "Film", 305, 2<<20)
	e.waitIn(saveRoute, "pausedUP")
	good, kept := e.film(keepRoute, "Other", 306, 1<<20)
	e.setLocation(good, filepath.Join(e.folder, "library"))
	e.waitState(good, "uploading")
	e.stop()

	db, err := loader.NewDB(filepath.Join(e.dir, "magnetdb"))
	require.NoError(t, err)
	records, err := db.ListKeeps()
	require.NoError(t, err)
	require.Len(t, records, 2)
	for h, b := range records {
		var r map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(b, &r))
		require.Contains(t, r, "owners")
		delete(r, "owners")
		b, err = json.Marshal(r)
		require.NoError(t, err)
		require.NoError(t, db.SaveKeep(h, b))
	}
	require.NoError(t, db.Close())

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
	_, err = os.Stat(filepath.Join(e.folder, "done", "Film"))
	require.ErrorIs(t, err, os.ErrNotExist)
}
