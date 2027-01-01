package http

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

const mossHash = "1111111111111111111111111111111111111111"

// A torrent's page lists its files, whether each is ready to play, and the links that show
// each one.
func TestTorrentPage(t *testing.T) {
	old := torrentFiles
	t.Cleanup(func() { torrentFiles = old })
	torrentFiles = func(dfs.Torrent) []torrentFileInfo {
		return []torrentFileInfo{
			{Path: "Moss/sample.mkv", Length: 50 << 20},
			{Path: "Moss/moss.mkv", Length: 4 << 30},
		}
	}

	ss := dtorrent.NewStats()
	ss.Add("radarr", &mockTorrent{hash: metainfo.NewHashFromHex(mossHash), name: "Moss"})
	film := &fakeTorrentFile{MemoryFile: dfs.NewMemoryFile(make([]byte, 16)), r: dfs.Readiness{Start: true, End: true}}
	route := dfs.NewMemory()
	require.NoError(t, route.Storage.Add(film, "/Moss/moss.mkv"))
	cfs, err := dfs.NewContainerFs(map[string]dfs.Filesystem{"/radarr": route})
	require.NoError(t, err)
	svc := &mockTorrentService{listLinksFunc: func() (map[string]string, error) {
		return map[string]string{
			"movies/Moss (2021)/Moss (2021).mkv": "/radarr/Moss/moss.mkv",
			"movies/Moss (2021)":                 "/",
		}, nil
	}}
	r, err := NewHandler(nil, ss, svc, nil, nil, nil, "", routesConf("radarr"), "", cfs)
	require.NoError(t, err)

	w := get(r, "/routes/radarr/torrents/"+mossHash)
	require.Equal(t, 200, w.Code)
	body := w.Body.String()
	require.Contains(t, body, "moss.mkv")
	require.Contains(t, body, "4.0 GiB")
	require.Contains(t, body, "/movies/Moss (2021)/Moss (2021).mkv")
	require.Contains(t, body, "Ready to play")
	require.Contains(t, body, "Not linked", "the sample isn't in the library")
	require.Contains(t, body, "In library")
	require.Contains(t, body, "of 2 files")
	require.Contains(t, body, `hx-get="/files/readiness?path=%2Fradarr%2FMoss%2Fmoss.mkv"`)

	// the Routes list links to it
	require.Contains(t, get(r, "/routes").Body.String(), `href="/routes/radarr/torrents/`+mossHash+`"`)

	w = get(r, "/routes/sonarr/torrents/"+mossHash)
	require.Equal(t, 404, w.Code)
	require.Contains(t, w.Body.String(), "isn't in this route any more")
	require.Contains(t, get(r, "/routes/sonarr/torrents/"+mossHash+"/body").Body.String(), "isn't in this route any more")
}

// A file whose start is here plays, but one nobody can send the rest of stops, and says so.
func TestTorrentFileReadiness(t *testing.T) {
	part, whole := dfs.Readiness{Start: true, End: true, Size: 100, Cached: 40}, dfs.Readiness{Start: true, End: true, Size: 100, Cached: 100}
	require.True(t, cutShort(torrentView{Stuck: true}, part))
	require.False(t, cutShort(torrentView{Stuck: true}, whole), "all of it is here")
	require.False(t, cutShort(torrentView{}, part), "someone can send the rest")

	for readiness, want := range map[string]string{"ready": "Ready to play", "part": "Starts, but may stop", "cold": "Not cached"} {
		require.Contains(t, renderToString(t, readinessButton(readiness, "/files/readiness", "moss.mkv")), want)
	}
	require.Equal(t, "tone-warn", readinessTone("part"))
}

// A torrent's page lists its peers in full, and acts on the whole torrent.
func TestTorrentPage_PeersAndActions(t *testing.T) {
	oldFiles, oldPeers := torrentFiles, torrentPeers
	t.Cleanup(func() { torrentFiles, torrentPeers = oldFiles, oldPeers })
	torrentFiles = func(dfs.Torrent) []torrentFileInfo {
		return []torrentFileInfo{{Path: "Moss/moss.mkv", Length: 4 << 30}, {Path: "Moss/extra.mkv", Length: 1 << 30}}
	}
	torrentPeers = func(dfs.Torrent) []dtorrent.PeerInfo {
		return []dtorrent.PeerInfo{
			{Addr: "203.0.113.7:51413", Client: "qBittorrent 5.1.0", Source: "Tracker", Down: 3 << 20, Have: 100, Of: 100, Seed: true},
			{Addr: "[2001:db8::1]:6881", Client: "Transmission 4.0", Source: "DHT", Up: 64 << 10, Have: 42, Of: 100},
		}
	}

	ss := dtorrent.NewStats()
	ss.Add("radarr", &mockTorrent{hash: metainfo.NewHashFromHex(mossHash), name: "Moss"})
	film := &fakeTorrentFile{MemoryFile: dfs.NewMemoryFile(make([]byte, 16))}
	extra := &fakeTorrentFile{MemoryFile: dfs.NewMemoryFile(make([]byte, 16))}
	route := dfs.NewMemory()
	require.NoError(t, route.Storage.Add(film, "/Moss/moss.mkv"))
	require.NoError(t, route.Storage.Add(extra, "/Moss/extra.mkv"))
	cfs, err := dfs.NewContainerFs(map[string]dfs.Filesystem{"/radarr": route})
	require.NoError(t, err)
	var deleted string
	svc := &mockTorrentService{
		listLinksFunc:      func() (map[string]string, error) { return nil, nil },
		removeFromHashFunc: func(r, h string) error { deleted = r + "/" + h; return nil },
	}
	r, err := NewHandler(nil, ss, svc, nil, nil, nil, "", routesConf("radarr"), "", cfs)
	require.NoError(t, err)

	body := get(r, "/routes/radarr/torrents/"+mossHash).Body.String()
	require.Contains(t, body, "203.0.113.7:51413", "addresses are shown in full")
	require.Contains(t, body, "[2001:db8::1]:6881")
	require.Contains(t, body, "qBittorrent 5.1.0")
	require.Contains(t, body, "Seeder")
	require.Contains(t, body, "42%")
	require.Contains(t, body, "3.0 MiB/s")
	require.Contains(t, body, "2 connected peers")
	require.Contains(t, body, "magnet:?xt=urn:btih:"+mossHash)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/routes/radarr/torrents/"+mossHash+"/prepare", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Header().Get("HX-Trigger"), "2 files")
	require.Equal(t, []dfs.Preparation{dfs.PrepareStart}, film.asked)
	require.Equal(t, []dfs.Preparation{dfs.PrepareStart}, extra.asked)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/routes/sonarr/torrents/"+mossHash+"/prepare", nil))
	require.Equal(t, http.StatusNotFound, w.Code)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/routes/radarr/torrents/"+mossHash+"?redirect=1", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "/routes", w.Header().Get("HX-Redirect"))
	require.Equal(t, "radarr/"+mossHash, deleted)
}

// A torrent's figures leave out what isn't known until its metadata arrives.
func TestTorrentTiles(t *testing.T) {
	p := torrentPage{Torrent: torrentView{Down: "1 B/s", Up: "2 B/s"}}
	require.Equal(t, []tile{{"Down", "1 B/s", ""}, {"Up", "2 B/s", ""}, {"Seeders", "0", "of 0 peers"}}, p.tiles())
	p.Torrent.Pieces, p.Torrent.Percent, p.Torrent.Progress = make([]pieceSegment, 1), 28, "28% · 287 of 1,024 pieces"
	p.Torrent.Seeders, p.Torrent.Peers, p.Files, p.Linked = 1, 1, make([]torrentFileView, 2), 1
	require.Equal(t, []tile{
		{"Cached", "28%", "287 of 1,024 pieces"},
		{"Down", "1 B/s", ""},
		{"Up", "2 B/s", ""},
		{"Seeders", "1", "of 1 peer"},
		{"In library", "1", "of 2 files"},
	}, p.tiles())
}

// The magnet link is copied by a button, and the release's name is only there when the title isn't it.
func TestTorrentPage_MagnetAndRelease(t *testing.T) {
	p := torrentPage{Magnet: "magnet:?xt=urn:btih:" + mossHash, Torrent: torrentView{Name: "Moss.2021.1080p"}}
	body := renderToString(t, torrentDetailBody(p))
	require.Contains(t, body, `data-copy="torrent-magnet"`)
	require.Contains(t, body, `value="magnet:?xt=urn:btih:`+mossHash+`"`)
	require.NotContains(t, body, "torrent-release")
	require.NotContains(t, body, "torrent-peers", "nobody is connected")
	p.Torrent.Library = libraryName{Title: "Moss (2021)"}
	require.Contains(t, renderToString(t, torrentDetailBody(p)), `<p class="torrent-release">Moss.2021.1080p</p>`)
}

// The torrent's state and buttons come first, then a tile for each figure.
func TestTorrentPage_FigureTiles(t *testing.T) {
	p := torrentPage{Torrent: torrentView{Name: "Moss", Health: health{Level: "warn", Label: "1 seeder", Reason: "Only one peer has all of it."}}}
	body := renderToString(t, torrentDetailBody(p))
	require.Equal(t, len(p.tiles()), strings.Count(body, `class="tile figure"`))
	require.Less(t, strings.Index(body, "Only one peer has all of it."), strings.Index(body, `class="tile figure"`))
}
