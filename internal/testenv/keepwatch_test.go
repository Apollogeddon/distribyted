package testenv

import (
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
