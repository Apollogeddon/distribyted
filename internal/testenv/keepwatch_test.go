package testenv

import (
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	dfs "github.com/Apollogeddon/distribyted/internal/fs"
)

// What's being saved can be asked for by someone else too, who may give up on it at any time.
func TestKeep_GoesOnWhenOthersStopAskingForItsPieces(t *testing.T) {
	for name, ask := range map[string]func(e *keepEnv, hash string) (stop func()){
		"a prepared file is cancelled": func(e *keepEnv, _ string) func() {
			f, err := e.app.FS.Open("/" + keepRoute + "/Film/film.mkv")
			require.NoError(e.t, err)
			e.t.Cleanup(func() { _ = f.Close() })
			p, ok := f.(dfs.Preparer)
			require.True(e.t, ok)
			p.Prepare(dfs.Request{What: dfs.PrepareAll})
			return func() { p.Prepare(dfs.Request{What: dfs.PrepareNone}) }
		},
		"a player is closed": func(e *keepEnv, hash string) func() {
			film, ok := e.app.Client.Torrent(metainfo.NewHashFromHex(hash))
			require.True(e.t, ok)
			r := film.Files()[0].NewReader()
			r.SetReadahead(8 << 20)
			_, err := r.Read(make([]byte, 1))
			require.NoError(e.t, err)
			return func() { _ = r.Close() }
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newKeepEnv(t)
			e.speed = 1 << 20
			e.start()
			film := randomContent(201, 8<<20)
			hash := e.add("Film", []PackFile{{Path: []string{"film.mkv"}, Content: film}})
			stop := ask(e, hash)
			e.setLocation(hash, e.folder)
			time.Sleep(1500 * time.Millisecond) // for it to wait on what they asked for
			require.Equal(t, "moving", e.info(hash).State)
			stop()
			for end := time.Now().Add(25 * time.Second); e.info(hash).State != "uploading"; time.Sleep(50 * time.Millisecond) {
				require.True(t, time.Now().Before(end), "it waits for what nobody asks for: %+v", e.info(hash))
			}
			e.requireFile("Film/film.mkv", film)
		})
	}
}

// dead adds a torrent that nobody has to a route.
func (e *keepEnv) dead(route, name string, seed uint64) (hash string) {
	e.t.Helper()
	seeder, err := NewSeeder()
	require.NoError(e.t, err)
	mi, err := seeder.AddPack(name, []PackFile{{Path: []string{"film.mkv"}, Content: randomContent(seed, 1<<20)}}, keepPiece)
	require.NoError(e.t, err)
	seeder.Stop()
	require.NoError(e.t, e.app.Service.AddTorrentMetaInfo(route, &mi))
	return mi.HashInfoBytes().HexString()
}

// A file chosen after the others were finished may have to wait for its turn, through a restart too.
func TestKeep_RemembersAFileChosenLater(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	pack := []PackFile{{Path: []string{"a.mkv"}, Content: randomContent(221, 1<<20)}, {Path: []string{"b.mkv"}, Content: randomContent(222, 1<<20)}}
	hash := e.add("Pack", pack)
	choose := func(priority string) {
		status, _ := e.post("filePrio", url.Values{"hash": {hash}, "id": {"1"}, "priority": {priority}})
		require.Equal(t, http.StatusOK, status)
	}
	choose("0")
	e.setLocation(hash, e.folder)
	e.waitState(hash, "uploading")
	var dead []string
	for i := range 3 { // all that are saved at a time
		h := e.dead(saveRoute, "Dead"+strconv.Itoa(i), uint64(223+i))
		dead = append(dead, h)
		require.Eventually(t, func() bool { return !e.app.Service.Keeps()[h].Waiting }, 20*time.Second, 20*time.Millisecond)
	}
	choose("1")
	i := e.info(hash)
	require.Equal(t, "moving", i.State)
	require.Less(t, i.Progress, 1.0)
	require.Positive(t, i.AmountLeft)
	e.stop()
	e.start()
	e.waitState(hash, "moving")
	for _, h := range dead {
		require.NoError(t, e.app.Service.RemoveFromHash(saveRoute, h))
	}
	e.connect(hash)
	e.waitState(hash, "uploading")
	e.requireFile("Pack/b.mkv", pack[1].Content)
}
