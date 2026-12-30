package testenv

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	atorrent "github.com/anacrolix/torrent"
	"github.com/stretchr/testify/require"

	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

// One route serves an app's downloads and its streams: what's added is saved, unless the app then moves
// it to the mount.

func (e *keepEnv) toMount(hash, location string) {
	e.t.Helper()
	status, body := e.post("setLocation", url.Values{"hashes": {hash}, "location": {location}})
	require.Equal(e.t, http.StatusOK, status, body)
}

// requireStreamed checks that a torrent looks in a route as if nothing had ever saved it.
func (e *keepEnv) requireStreamed(route, name string, film []byte) {
	e.t.Helper()
	i := e.waitIn(route, "uploading")
	require.Equal(e.t, "/fuse/"+route, i.SavePath)
	require.Equal(e.t, "/fuse/"+route+"/"+name, i.ContentPath)
	require.InDelta(e.t, 1, i.Progress, 0)
	require.InDelta(e.t, -2, i.RatioLimit, 0)
	require.Zero(e.t, i.AmountLeft)
	e.requireStreamsFrom("/"+route+"/"+name+"/film.mkv", film)
}

func (e *keepEnv) restart() {
	e.t.Helper()
	e.stop()
	e.start()
}

func TestSaveStream_StreamsWhatItWasSaving(t *testing.T) {
	for name, location := range map[string]string{"its folder in the mount": "/fuse/" + saveRoute, "the mount": "/fuse"} {
		t.Run(name, func(t *testing.T) {
			e := newSaveEnv(t)
			e.speed = 2 << 20
			e.start()
			hash, film := e.film(saveRoute, "Film", 401, 6<<20)
			require.Eventually(t, func() bool { return e.info(hash).Progress > 0.2 }, 60*time.Second, 5*time.Millisecond)
			e.toMount(hash, location)
			require.Empty(t, e.onDisk())
			e.requireStreamed(saveRoute, "Film", film)
			e.toMount(hash, location) // saying so again changes nothing
			require.Empty(t, e.app.Service.Keeps())

			e.restart()
			e.connect(hash)
			e.requireStreamed(saveRoute, "Film", film)
			require.Empty(t, e.onDisk())
			require.Empty(t, e.app.Service.Keeps())
		})
	}
}

func TestSaveStream_StreamsWhatWasSaved(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	hash, film := e.film(saveRoute, "Film", 402, 2<<20)
	e.waitIn(saveRoute, "pausedUP")
	library := filepath.Join(e.folder, "library.mkv")
	require.NoError(t, os.Link(filepath.Join(e.folder, "done/Film/film.mkv"), library))

	// no answer may have an app import a file that has gone
	stop, polled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(polled)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, err := os.Stat(filepath.Join(e.folder, "done/Film/film.mkv"))
			for _, i := range e.in(saveRoute) {
				if err != nil && (i.State != "uploading" || i.SavePath != "/fuse/"+saveRoute) {
					t.Errorf("once its file had gone: %+v", i)
				}
			}
		}
	}()
	defer func() { <-polled }()
	defer close(stop)
	e.toMount(hash, "/fuse/"+saveRoute)
	e.requireStreamed(saveRoute, "Film", film)
	require.Equal(t, []string{"library.mkv"}, e.onDisk(), "the library's is another name")
	e.requireFile("library.mkv", film)
}

func TestSaveStream_GoesOnStreamingAfterARestart(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	hash, film := e.film(saveRoute, "Film", 405, 2<<20)
	e.waitIn(saveRoute, "pausedUP")
	library := filepath.Join(e.folder, "library.mkv")
	require.NoError(t, os.Link(filepath.Join(e.folder, "done/Film/film.mkv"), library))
	e.toMount(hash, "/fuse/"+saveRoute)
	e.restart()
	e.connect(hash)
	e.requireStreamed(saveRoute, "Film", film)
	require.Equal(t, []string{"library.mkv"}, e.onDisk())
}

// What was saved for good stays, whatever its route does.
func TestSaveStream_LeavesWhatWasSavedForGood(t *testing.T) {
	for name, location := range map[string]string{"where it was": "done", "elsewhere": "library"} {
		t.Run(name, func(t *testing.T) {
			e := newSaveEnv(t)
			e.start()
			hash, film := e.film(saveRoute, "Film", 403, 2<<20)
			e.waitIn(saveRoute, "pausedUP")
			to := filepath.Join(e.folder, location)
			e.setLocation(hash, to)
			require.Eventually(t, func() bool {
				k := e.app.Service.Keeps()[hash]
				return k.State == dtorrent.KeepDone && k.Location == to
			}, 30*time.Second, 10*time.Millisecond)
			for range 2 {
				status, body := e.post("setLocation", url.Values{"hashes": {hash}, "location": {"/fuse/" + saveRoute}})
				require.Equal(t, http.StatusConflict, status)
				require.Contains(t, body, "saved to disk already")
				e.requireFile(location+"/Film/film.mkv", film)
				e.restart()
				e.waitIn(saveRoute, "pausedUP")
			}
		})
	}
}

// Another app's download is that app's.
func TestSaveStream_LeavesTheOtherRouteItsFiles(t *testing.T) {
	e := newSharedEnv(t)
	e.start()
	hash, film := e.film(saveRoute, "Film", 404, 2<<20)
	e.again(otherRoute, "Film", film)
	e.waitIn(otherRoute, "pausedUP")
	e.toMount(hash, "/fuse/"+saveRoute)
	for range 2 {
		e.requireStreamed(saveRoute, "Film", film)
		i := e.waitIn(otherRoute, "pausedUP")
		require.InDelta(t, 0, i.RatioLimit, 0, "it's this one's alone now")
		require.Equal(t, e.routes[otherRoute], i.SavePath)
		e.requireFile("done/Film/film.mkv", film)
		e.restart()
		e.connect(hash)
	}
	e.toMount(hash, "/fuse/"+otherRoute)
	require.Empty(t, e.onDisk())
	e.requireStreamed(otherRoute, "Film", film)
}

// An app that knows the hash can say so before the torrent has its metadata, or as it's being added.
func TestSaveStream_SaidAsItsAdded(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	var hashes []string
	for n := range 12 {
		film := randomContent(uint64(410+n), 1<<20)
		name := "Film" + string(rune('A'+n))
		mi, err := e.seeder.AddPack(name, []PackFile{{Path: []string{"film.mkv"}, Content: film}}, keepPiece)
		require.NoError(t, err)
		hash := mi.HashInfoBytes().HexString()
		hashes = append(hashes, hash)
		added := make(chan error, 1)
		go func() {
			if n%2 == 0 {
				added <- e.app.Service.AddTorrentMetaInfo(saveRoute, &mi)
				return
			}
			m, err := mi.MagnetV2()
			if err == nil {
				err = e.app.Service.AddMagnet(saveRoute, m.String())
			}
			added <- err
		}()
		require.Eventually(t, func() bool { return len(e.app.Service.RoutesOf(hash)) > 0 }, 10*time.Second, 50*time.Microsecond)
		time.Sleep(time.Duration(n) * 300 * time.Microsecond)
		e.toMount(hash, "/fuse/"+saveRoute)
		e.connect(hash)
		require.NoError(t, <-added)
		require.Empty(t, e.app.Service.Keeps())
		e.requireStreamsFrom("/"+saveRoute+"/"+name+"/film.mkv", film)
	}
	require.Empty(t, e.onDisk())
	for _, hash := range hashes {
		e.waitState(hash, "uploading")
	}
}

// A stream that's then saved has been imported already, so nothing may take it for a download.
func TestSaveStream_ASavedStreamIsNoDownload(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	hash, film := e.film(saveRoute, "Film", 430, 2<<20)
	e.toMount(hash, "/fuse")
	e.requireStreamed(saveRoute, "Film", film)
	e.setLocation(hash, e.routes[saveRoute])
	for range 2 {
		require.Eventually(t, func() bool { return e.info(hash).SavePath == e.routes[saveRoute] }, 30*time.Second, 10*time.Millisecond)
		i := e.waitIn(saveRoute, "uploading")
		require.InDelta(t, -2, i.RatioLimit, 0)
		e.requireFile("done/Film/film.mkv", film)
		e.restart()
	}
	status, _ := e.post("setLocation", url.Values{"hashes": {hash}, "location": {"/fuse"}})
	require.Equal(t, http.StatusConflict, status)
}

// Adding one that streams again asks for the download it was added for. The app may still show the
// stream in its library, so it isn't one to move or delete.
func TestSaveStream_AddedAgainIsSaved(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	hash, film := e.film(saveRoute, "Film", 431, 2<<20)
	e.toMount(hash, "/fuse")
	e.requireStreamed(saveRoute, "Film", film)
	e.again(saveRoute, "Film", film)
	for range 2 {
		require.InDelta(t, -2, e.waitIn(saveRoute, "pausedUP").RatioLimit, 0)
		e.requireFile("done/Film/film.mkv", film)
		e.requireStreamsFrom("/"+saveRoute+"/Film/film.mkv", film)
		e.restart()
	}
	e.waitIn(saveRoute, "pausedUP")
	e.toMount(hash, "/fuse")
	require.Empty(t, e.onDisk())
	e.connect(hash)
	e.requireStreamed(saveRoute, "Film", film)
}

func TestSaveStream_ARouteThatStartsToSaveLeavesItsStreams(t *testing.T) {
	e := newSaveEnv(t)
	folder := e.routes[saveRoute]
	e.routes = map[string]string{saveRoute: ""}
	e.start()
	hash, film := e.film(saveRoute, "Film", 432, 1<<20)
	e.requireStreamed(saveRoute, "Film", film)
	e.routes = map[string]string{saveRoute: folder}
	for range 2 {
		e.restart()
		e.connect(hash)
		e.requireStreamed(saveRoute, "Film", film)
		require.Empty(t, e.onDisk())
	}
}

// Someone who asked to keep a finished download, and then to stream it before that was done, gets the
// stream: nothing was saved for good yet.
func TestSaveStream_BeforeItsSavedForGood(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	hash, film := e.film(saveRoute, "Film", 440, 2<<20)
	e.waitIn(saveRoute, "pausedUP")
	svc := e.app.Service
	require.NoError(t, os.WriteFile(filepath.Join(e.folder, "Film"), nil, 0o600)) // so that it can't be done
	require.NoError(t, svc.SetLocation([]string{hash}, e.folder))
	require.Eventually(t, func() bool { return svc.Keeps()[hash].State == dtorrent.KeepFailed }, 30*time.Second, 10*time.Millisecond)
	e.toMount(hash, "/fuse")
	require.Equal(t, []string{"Film"}, e.onDisk())
	e.requireStreamed(saveRoute, "Film", film)
}

// A crash as the files are being removed mustn't leave a finished download whose files are gone.
func TestSaveStream_FinishesRemovingAfterACrash(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	hash, film := e.film(saveRoute, "Film", 441, 2<<20)
	e.waitIn(saveRoute, "pausedUP")
	e.stop()
	require.Equal(t, 1, e.editRecords(func(r map[string]json.RawMessage) { r["going"] = json.RawMessage("true") }))
	e.start()
	require.Empty(t, e.app.Service.Keeps())
	e.connect(hash)
	e.requireStreamed(saveRoute, "Film", film)
	require.Eventually(t, func() bool { return len(e.onDisk()) == 0 }, 10*time.Second, 10*time.Millisecond)
	e.restart()
	require.Empty(t, e.app.Service.Keeps())
}

// Who an older record is for is a guess, which mustn't cost anyone files saved for good.
func TestSaveStream_LeavesWhatAnOlderVersionSaved(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	hash, film := e.film(saveRoute, "Film", 442, 2<<20)
	e.waitIn(saveRoute, "pausedUP")
	e.stop()
	require.Equal(t, 1, e.editRecords(func(r map[string]json.RawMessage) { delete(r, "owners") }))
	e.start()
	e.waitIn(saveRoute, "pausedUP")
	status, _ := e.post("setLocation", url.Values{"hashes": {hash}, "location": {"/fuse"}})
	require.Equal(t, http.StatusConflict, status)
	require.InDelta(t, 0, e.waitIn(saveRoute, "pausedUP").RatioLimit, 0, "asking changes nothing")
	e.requireFile("done/Film/film.mkv", film)
}

// A magnet can be in its route for as long as nobody has its metadata.
func TestSaveStream_SaidBeforeItsMetadata(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	e.app.Service.SetAddTimeout(1)
	film := randomContent(443, 1<<20)
	mi, err := e.seeder.AddPack("Film", []PackFile{{Path: []string{"film.mkv"}, Content: film}}, keepPiece)
	require.NoError(t, err)
	m, err := mi.MagnetV2()
	require.NoError(t, err)
	hash := mi.HashInfoBytes().HexString()
	require.NoError(t, e.app.Service.AddMagnet(saveRoute, m.String()))
	require.Equal(t, "metaDL", e.info(hash).State)
	e.toMount(hash, "/fuse/"+saveRoute)
	require.Equal(t, "/fuse/"+saveRoute, e.info(hash).SavePath)
	e.connect(hash)
	e.requireStreamed(saveRoute, "Film", film)
	require.Empty(t, e.app.Service.Keeps())
	require.Empty(t, e.onDisk())
}

// Seeders leave a torrent that has it all, and nothing but the saved ones may find them again for
// minutes: a film saved, then streamed, has to play at once all the same.
func TestSaveStream_FindsItsSeedersAgain(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	film := randomContent(406, 6<<20)
	mi, err := e.seeder.AddPack("Film", []PackFile{{Path: []string{"film.mkv"}, Content: film}}, keepPiece)
	require.NoError(t, err)
	require.NoError(t, e.app.Service.AddTorrentMetaInfo(saveRoute, &mi))
	tor, ok := e.app.Client.Torrent(mi.HashInfoBytes())
	require.True(t, ok)
	tor.AddPeers([]atorrent.PeerInfo{{Addr: stringAddr(loopback(e.seeder.PeerAddr())), Trusted: true}}) // once only
	e.waitIn(saveRoute, "pausedUP")
	for _, c := range tor.PeerConns() {
		_ = c.Close()
	}
	require.Eventually(t, func() bool { return tor.Stats().ActivePeers == 0 }, 30*time.Second, 10*time.Millisecond)
	e.toMount(mi.HashInfoBytes().HexString(), "/fuse/"+saveRoute)
	e.requireStreamed(saveRoute, "Film", film)
}

// With one route for both, a stream still goes with its last link, and so does the copy someone kept
// that a library has too: left there, deleting the library's wouldn't free any space.
func TestSaveStream_GoesWithItsLastLink(t *testing.T) {
	for name, kept := range map[string]bool{"a stream": false, "a stream that was kept": true} {
		t.Run(name, func(t *testing.T) {
			e := newSaveEnv(t)
			e.speed = 4 << 20
			e.start()
			hash, film := e.film(saveRoute, "Film", 407, 4<<20)
			e.toMount(hash, "/fuse/"+saveRoute)
			require.NoError(t, e.app.FS.Mkdir("/movies"))
			link, library := "/movies/film.mkv", filepath.Join(e.folder, "library.mkv")
			require.NoError(t, e.app.FS.Link("/"+saveRoute+"/Film/film.mkv", link))
			if kept {
				saved := filepath.Join(e.folder, "done")
				e.setLocation(hash, saved)
				require.Eventually(t, func() bool { return e.app.Service.Keeps()[hash].State == dtorrent.KeepDone }, 30*time.Second, 10*time.Millisecond)
				require.NoError(t, os.Link(filepath.Join(saved, "Film/film.mkv"), library))
			}
			require.NoError(t, e.app.FS.Remove(link))
			require.Eventually(t, func() bool { return len(e.in(saveRoute)) == 0 }, 10*time.Second, 10*time.Millisecond)
			if !kept {
				require.Empty(t, e.onDisk())
				return
			}
			require.Equal(t, []string{"library.mkv"}, e.onDisk())
			e.requireFile("library.mkv", film)
		})
	}
}
