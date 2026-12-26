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
	require.Equal(t, first.Name+" · 3 files linked", got.About())
	require.Contains(t, got.DeleteQuestion(), "“The Library's Name”")

	p.Stuck, p.StuckTotal = []torrentView{got}, 5
	body := renderToString(t, routesView(p))
	require.Contains(t, body, "Needs you")
	require.Contains(t, body, `hx-post="`+got.Href+`/peers"`)
	require.Contains(t, body, "Show all 5")
	require.Contains(t, body, "5 need you.")
	require.NotContains(t, renderToString(t, routesView(plain)), "Needs you")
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
}

func renderToString(t *testing.T, c templ.Component) string {
	t.Helper()
	var b strings.Builder
	require.NoError(t, c.Render(t.Context(), &b))
	return b.String()
}
