package http

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/torrent"
)

func TestTitleOf(t *testing.T) {
	for p, want := range map[string]string{
		"/films/Arrival (2016)/Arrival (2016) 1080p.mkv":  "Arrival (2016)",
		"/shows/Some Show/Season 01/Some Show S01E01.mkv": "Some Show",
		"/shows/Some Show/Specials/Extra.mkv":             "Some Show",
		"/films/Arrival (2016).mkv":                       "Arrival (2016)",
		"/Arrival.mkv":                                    "Arrival",
		"/shows/Season of the Witch/film.mkv":             "Season of the Witch",
		"/films/Arrival (2016)/CD1/arrival.mkv":           "Arrival (2016)",
		"/films/Arrival (2016)/Subs/arrival.en.srt":       "Arrival (2016)",
		"/films/Extras (2005)/film.mkv":                   "Extras (2005)",
	} {
		require.Equal(t, want, titleOf(p), p)
	}
}

func TestTorrentTitles(t *testing.T) {
	s := &mockTorrentService{listLinksFunc: func() (map[string]string, error) {
		return map[string]string{
			"/shows/Some Show/Season 1/e1.mkv": "/tv/Some.Show.S01/e1.mkv",
			"/shows/Some Show/Season 1/e2.mkv": "/tv/Some.Show.S01/e2.mkv",
			"/films/One (2001)/one.mkv":        "/movies/Collection/one.mkv",
			"/films/Two (2002)/two.mkv":        "/movies/Collection/two.mkv",
			"/films/Three (2003)/three.mkv":    "/movies/Three.2003.mkv",
		}, nil
	}}
	require.Equal(t, map[string]libraryName{
		"tv/Some.Show.S01":      {Title: "Some Show", Files: 2},
		"movies/Collection":     {Files: 2}, // no one name fits both films
		"movies/Three.2003.mkv": {Title: "Three (2003)", Files: 1},
	}, torrentTitles(s))
	require.Empty(t, torrentTitles(nil))
}

func TestStuck(t *testing.T) {
	for _, c := range []struct {
		age           float64
		peers, pieces int
		want          bool
	}{
		{age: 60, pieces: 9, want: true},
		{age: 5, pieces: 9},            // still connecting
		{age: 60, pieces: 9, peers: 1}, // someone may have it
		{age: 60},                      // still looking for its file list
		{age: 600, want: true},
	} {
		require.Equal(t, c.want, stuck(&torrent.TorrentStats{AgeSeconds: c.age, Peers: c.peers, TotalPieces: c.pieces}), "%+v", c)
	}
}

// The names links give torrents are what the page shows and searches, beside the release's own.
func TestLibraryNamesAndProblems(t *testing.T) {
	stats := searchStats()
	plain := newRoutesPageFor(routesConf("radarr"), stats, nil, "", "")
	first := plain.Routes[0].Torrents[0]
	titles := map[string]libraryName{torrentKey("/" + first.Route + "/" + first.Name): {Title: "The Library's Name", Files: 3}}
	p := newRoutesPageFor(routesConf("radarr"), stats, titles, "library's", "")
	require.Equal(t, 1, p.Shown)
	got := p.Routes[0].Torrents[0]
	require.Equal(t, "The Library's Name", got.Title())
	require.Equal(t, first.Name, got.Release())
	require.Empty(t, first.Release(), "its name is already the release's own")
	require.Contains(t, got.DeleteQuestion(), "“The Library's Name”")

	p.Stuck, p.StuckTotal = []torrentView{got}, 5
	require.NotContains(t, renderToString(t, routesView(p)), `id="stuck-title"`, "a search shows its results first")

	all := newRoutesPageFor(routesConf("radarr"), stats, titles, "", "")
	all.Stuck, all.StuckTotal = []torrentView{got}, 5
	body := renderToString(t, routesView(all))
	require.Contains(t, body, `id="stuck-title"`)
	require.Contains(t, body, `hx-post="`+got.Href+`/peers"`)
	require.Contains(t, body, "Show all 5")
	require.Contains(t, body, "5 need you.")
	require.Contains(t, body, "No file list", "there's nothing of it to play")
	require.NotContains(t, renderToString(t, routesView(plain)), `id="stuck-title"`)

	// sorted by what needs attention, all of them are already in view
	all.Sort = "attention"
	require.NotContains(t, renderToString(t, routesView(all)), "Show all 5")
}

// A torrent that needs someone is listed at the top or in its route, not both.
func TestLiftStuck(t *testing.T) {
	a, b, c := torrentView{ID: "a", Stuck: true}, torrentView{ID: "b"}, torrentView{ID: "c", Stuck: true}
	p := routesPage{Stuck: []torrentView{a}, StuckTotal: 2, Routes: []routeView{
		{Name: "films", Torrents: []torrentView{a, b, c}, Total: 3},
		{Name: "shows", Torrents: []torrentView{{ID: "d"}}, Total: 1},
	}}
	p.liftStuck()
	require.Equal(t, []torrentView{b, c}, p.Routes[0].Torrents, "one there's no room for at the top stays in its route")
	require.Equal(t, 1, p.Routes[0].Above)
	require.Zero(t, p.Routes[1].Above)
	require.Contains(t, renderToString(t, routesTable(p)), "3 torrents, 1 above")

	// a route with all of its torrents at the top isn't empty
	p = routesPage{Stuck: []torrentView{a}, StuckTotal: 1, Routes: []routeView{{Name: "films", Torrents: []torrentView{a}, Total: 1}}}
	p.liftStuck()
	require.NotContains(t, renderToString(t, routesTable(p)), "No torrents yet")
}

// Until a torrent has been looking for its file list for a while, it isn't stuck; then its state
// says so, and one that's all here never is.
func TestTorrentStatus(t *testing.T) {
	waiting := newTorrentView("films", &torrent.TorrentStats{AgeSeconds: 60})
	require.Equal(t, "Fetching metadata", waiting.Status().Label)
	given := newTorrentView("films", &torrent.TorrentStats{AgeSeconds: 600})
	require.Equal(t, "No peers", given.Status().Label)
	require.Contains(t, given.Status().Reason, "file list")

	all := newTorrentView("films", &torrent.TorrentStats{AgeSeconds: 600, TotalPieces: 4, PieceChunks: []*torrent.PieceChunk{{Status: torrent.Complete, NumPieces: 4}}})
	require.False(t, all.Stuck)
	require.Equal(t, "ok", all.Status().Level)
	require.Equal(t, 100, all.Percent)
}

// A torrent nobody shares comes before one short of seeders, even while it has no file list,
// and titles order the rest.
func TestSortTorrents_Library(t *testing.T) {
	warn, wait, ok := health{Level: "warn"}, health{Level: "wait"}, health{Level: "ok"}
	ts := []torrentView{
		{Name: "a.release", Library: libraryName{Title: "Zebra"}, Health: ok},
		{Name: "z.release", Library: libraryName{Title: "Aardvark"}, Health: warn},
		{Name: "m.release", Health: wait, Stuck: true},
	}
	names := func() (out []string) {
		for _, t := range ts {
			out = append(out, t.Title())
		}
		return out
	}
	sortTorrents(ts, "name")
	require.Equal(t, []string{"Aardvark", "m.release", "Zebra"}, names())
	sortTorrents(ts, "attention")
	require.Equal(t, []string{"m.release", "Aardvark", "Zebra"}, names())
}

func TestFindPeers(t *testing.T) {
	var asked string
	var fail error
	r := gin.New()
	r.POST("/routes/:route/torrents/:hash/peers", findPeersHandler(&mockTorrentService{findPeersFunc: func(h string) error { asked = h; return fail }}))
	post := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/routes/films/torrents/ABC/peers", nil))
		return w
	}
	w := post()
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "abc", asked)
	require.Contains(t, w.Header().Get("HX-Trigger"), "Looking for peers")
	fail = errors.New("no torrent")
	require.Equal(t, http.StatusNotFound, post().Code)

	w = httptest.NewRecorder()
	r = gin.New()
	r.POST("/peers", findPeersHandler(nil))
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/peers", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func renderToString(t *testing.T, c templ.Component) string {
	t.Helper()
	var b strings.Builder
	require.NoError(t, c.Render(t.Context(), &b))
	return b.String()
}
