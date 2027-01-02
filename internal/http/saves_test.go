package http

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

func TestQBitTorrent_SavedToDisk(t *testing.T) {
	tor := sizedTorrent(1, 0)
	hash := tor.hash.HexString()
	ts := &dtorrent.TorrentStats{Hash: hash, Added: time.Unix(1000, 0)}
	show := func(k dtorrent.Kept) qBitTorrent {
		k.Hash, k.ByHand = hash, true
		return newQBitTorrent(tor, ts, "films", "/mnt", map[string]dtorrent.Kept{hash: k})
	}
	saved := filepath.Join("/disk", "Film.1")

	q := show(dtorrent.Kept{Location: "/disk", Size: 1000, Done: 250})
	require.Equal(t, "moving", q.State)
	require.Equal(t, "/mnt/films", q.SavePath, "the old place until it's done")
	require.InDelta(t, 0.25, q.Progress, 0)
	require.Equal(t, []int64{1000, 1 << 30, 250, 750, -1}, []int64{q.Size, q.TotalSize, q.Completed, q.AmountLeft, q.CompletionOn})
	require.Equal(t, int64(qBitNoEta), q.Eta)

	// all of it written isn't all of it there
	q = show(dtorrent.Kept{Location: "/disk", Size: 1000, Done: 1000})
	require.Equal(t, int64(1), q.AmountLeft)
	require.Less(t, q.Progress, 1.0)

	q = show(dtorrent.Kept{Location: "/disk", State: dtorrent.KeepFailed, Size: 1000, Done: 250})
	require.Equal(t, "error", q.State)

	q = show(dtorrent.Kept{Location: "/disk", State: dtorrent.KeepDone, Size: 1000, Done: 1000, Finished: time.Unix(2000, 0)})
	require.Equal(t, "uploading", q.State)
	require.Equal(t, []string{"/disk", saved}, []string{q.SavePath, q.ContentPath})
	require.InDelta(t, 1, q.Progress, 0)
	require.Zero(t, q.AmountLeft)
	require.Equal(t, int64(2000), q.CompletionOn)

	// one that's moved again is complete all along, as qBittorrent has it
	q = show(dtorrent.Kept{Location: "/other", From: "/disk", Size: 1000, Done: 10})
	require.Equal(t, "moving", q.State)
	require.Equal(t, saved, q.ContentPath)
	require.InDelta(t, 1, q.Progress, 0)
	require.Zero(t, q.AmountLeft)

	// one that isn't known yet has nothing to move
	bare := &mockTorrent{hash: tor.hash, name: "Film.1"}
	q = newQBitTorrent(bare, ts, "films", "/mnt", map[string]dtorrent.Kept{hash: {Location: "/disk", ByHand: true}})
	require.Equal(t, "metaDL", q.State)

	// what another route saves streams in this one
	other := dtorrent.Kept{Location: "/disk", Size: 1000, Done: 250, Routes: []string{"films-4k"}}
	q = newQBitTorrent(tor, ts, "films", "/mnt", map[string]dtorrent.Kept{hash: other})
	require.Equal(t, []string{"uploading", "/mnt/films"}, []string{q.State, q.SavePath})
	require.InDelta(t, 1, q.Progress, 0)

	for state, filters := range map[string][]string{
		"moving": {"moving", "all", "active"}, "error": {"errored", "all"},
	} {
		for _, f := range []string{"moving", "errored", "downloading", "completed", "seeding", "paused"} {
			require.Equal(t, strings.Contains(strings.Join(filters, " "), f), qBitFilterMatches(f, state), "%s in %s", state, f)
		}
	}
}

// In a route that saves to disk, a torrent is a download as Radarr and Sonarr know them.
func TestQBitTorrent_OfARouteThatSaves(t *testing.T) {
	tor := sizedTorrent(1, 0)
	hash := tor.hash.HexString()
	folder := filepath.Join("/disk", "films")
	ts := &dtorrent.TorrentStats{Hash: hash, Added: time.Unix(1000, 0)}
	show := func(peers int, k *dtorrent.Kept) qBitTorrent {
		ts.Peers = peers
		keeps := map[string]dtorrent.Kept{}
		if k != nil {
			k.Hash, k.Location, k.Routes = hash, folder, []string{"films"}
			keeps[hash] = *k
		}
		return newQBitTorrent(tor, ts, "films", "/mnt", keeps)
	}
	for state, tc := range map[string]struct {
		peers   int
		k       dtorrent.Kept
		filters string
	}{
		"queuedDL":    {1, dtorrent.Kept{Waiting: true, Size: 1000}, "downloading"},
		"stalledDL":   {0, dtorrent.Kept{Size: 1000}, "downloading stalled stalled_downloading"},
		"downloading": {1, dtorrent.Kept{Size: 1000, Done: 250}, "downloading"},
		"error":       {1, dtorrent.Kept{Size: 1000, State: dtorrent.KeepFailed}, "errored"},
		"pausedUP":    {1, dtorrent.Kept{Size: 1000, Done: 1000, State: dtorrent.KeepDone}, "completed paused stopped"},
	} {
		q := show(tc.peers, &tc.k)
		require.Equal(t, state, q.State)
		require.Equal(t, []string{folder, filepath.Join(folder, "Film.1")}, []string{q.SavePath, q.ContentPath}, state)
		limit := -2.0
		if state == "pausedUP" {
			limit = 0
		}
		require.InDelta(t, limit, q.RatioLimit, 0, state)
		for _, f := range []string{"downloading", "stalled", "stalled_downloading", "errored", "completed", "paused", "stopped", "seeding", "moving"} {
			require.Equal(t, slices.Contains(strings.Fields(tc.filters), f), qBitFilterMatches(f, state), "%s in %s", state, f)
		}
	}

	// one that waits for what's played isn't a slow one, and may have let its peers go
	require.Equal(t, "queuedDL", show(0, &dtorrent.Kept{Yielding: true, Size: 1000, Done: 250}).State)

	// another app has it too, or someone wants it there for good: it isn't to be moved or removed
	q := show(1, &dtorrent.Kept{Size: 1000, Done: 1000, State: dtorrent.KeepDone, Shared: true})
	require.Equal(t, "pausedUP", q.State)
	require.InDelta(t, -2, q.RatioLimit, 0)

	q = show(1, nil)
	require.Equal(t, "uploading", q.State, "one that streamed before the route saved")
	require.Equal(t, "/mnt/films/Film.1", q.ContentPath)
}

func TestSaveView_OfARouteThatSaves(t *testing.T) {
	v := newSaveView(dtorrent.Kept{Waiting: true, ByRoute: true, Size: 1000}, "Film", "/film")
	require.Equal(t, "Waiting to be saved", v.Label)
	page := func(v saveView) string {
		var b strings.Builder
		require.NoError(t, torrentSave(v, "/film/keep").Render(t.Context(), &b))
		return b.String()
	}
	require.NotContains(t, page(v), "<button")
	require.NotContains(t, page(v), yieldingNote)
	v = newSaveView(dtorrent.Kept{Yielding: true, ByRoute: true, Size: 1000, Done: 120}, "Film", "/film")
	require.Equal(t, []string{"Waiting at 12%", "clock"}, []string{v.Label, v.Icon()})
	require.Contains(t, page(v), yieldingNote)
	v = newSaveView(dtorrent.Kept{ByRoute: true, State: dtorrent.KeepFailed, Problem: "The disk is full"}, "Film", "/film")
	require.Contains(t, page(v), "Try again")
	require.NotContains(t, page(v), "Stop")
	v.NoStop = false
	require.Contains(t, page(v), "Stop saving")
}

func TestQBitTorrentDelete_WithFiles(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var kept, gone []string
	s := &mockTorrentService{
		removeFromHashOnlyFunc: func(h string) error { kept = append(kept, h); return nil },
		removeWithFilesFunc:    func(h string) error { gone = append(gone, h); return nil },
	}
	r := gin.New()
	r.POST("/delete", qBitTorrentsDeleteHandler(s, newAskers()))
	for _, form := range []url.Values{
		{"hashes": {"aa"}}, {"hashes": {"bb"}, "deleteFiles": {"false"}}, {"hashes": {"cc|dd"}, "deleteFiles": {"true"}},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/delete", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
	}
	require.Equal(t, []string{"aa", "bb"}, kept)
	require.Equal(t, []string{"cc", "dd"}, gone)
}

func TestDashboard_Saves(t *testing.T) {
	stubBanner(t, nil, 0)
	svc := &mockTorrentService{listLinksFunc: func() (map[string]string, error) { return nil, nil }}
	svc.keeps = map[string]dtorrent.Kept{}
	d := &dashboard{ss: dtorrent.NewStats(), svc: svc}
	now := time.Now()
	for i := 1; i <= 7; i++ {
		tor := sizedTorrent(i, 3)
		d.ss.Add("films", tor)
		k := dtorrent.Kept{Hash: tor.hash.HexString(), Location: "/disk", Size: 100, Done: int64(i) * 10}
		switch i {
		case 2:
			k.State, k.Finished = dtorrent.KeepDone, now.Add(-time.Hour)
		case 3:
			k.State, k.Problem = dtorrent.KeepFailed, "The disk is full"
		case 7:
			k.State, k.Finished = dtorrent.KeepDone, now.Add(-48*time.Hour)
		}
		svc.keeps[k.Hash] = k
	}
	st := d.stats(now, true)
	var labels []string
	for _, s := range st.Saves {
		labels = append(labels, s.Title+": "+s.Label)
	}
	require.Equal(t, []string{"Film.3: The disk is full", "Film.6: Saving to disk 60%", "Film.5: Saving to disk 50%", "Film.4: Saving to disk 40%"}, labels)
	require.Equal(t, 2, st.MoreSaves, "one saved long ago isn't news")
	require.Equal(t, "Working, but Film.3 couldn't be saved to disk.", st.State.Text)

	html := renderToString(t, dashboardStatsView(st))
	require.Contains(t, html, `aria-valuenow="60"`)
	require.NotContains(t, html, "/disk\"", "where is on the torrent's page")
	require.NotContains(t, html, "/keep")

	svc.keeps = nil
	require.NotContains(t, renderToString(t, dashboardStatsView(d.stats(now, true))), "Saving to disk")
}

func TestTorrentPage_Save(t *testing.T) {
	ss := dtorrent.NewStats()
	tor := sizedTorrent(1, 3)
	hash := tor.hash.HexString()
	ss.Add("films", tor)
	svc := &mockTorrentService{listLinksFunc: func() (map[string]string, error) { return nil, nil }}
	page := func(k dtorrent.Kept) string {
		k.Hash, k.Location, k.Size = hash, "/disk/films", 2<<30
		svc.keeps = map[string]dtorrent.Kept{hash: k}
		p, status := newTorrentPage(ss, svc, nil, "films", hash)
		require.Equal(t, http.StatusOK, status)
		return renderToString(t, torrentSave(*p.Save, p.KeepURL))
	}
	html := page(dtorrent.Kept{Done: 1 << 30})
	for _, s := range []string{"Saving to disk 50%", "1.0 GiB of 2.0 GiB", "/disk/films", "Stop"} {
		require.Contains(t, html, s)
	}
	require.NotContains(t, html, "Try again")
	require.Contains(t, page(dtorrent.Kept{State: dtorrent.KeepFailed, Problem: "The disk is full"}), "Try again")
	html = page(dtorrent.Kept{State: dtorrent.KeepDone, Done: 2 << 30, Finished: time.Now()})
	require.Contains(t, html, "Saved to disk")
	require.NotContains(t, html, "<button")

	r, err := NewHandler(nil, ss, svc, nil, nil, nil, "", routesConf("films"), "", nil)
	require.NoError(t, err)
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, torrentHref("films", hash)+"/keep", nil))
		require.Equal(t, http.StatusOK, w.Code)
	}
	require.Equal(t, []string{hash}, svc.retried)
	require.Equal(t, []string{hash}, svc.stopped)
}

// A torrent in the categories of two apps is removed only from that of the one that says so.
func TestQBitTorrentDelete_SaysWhoseItIs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := &mockTorrentService{removeFromHashOnlyFunc: func(string) error { return nil }}
	who := newAskers()
	r := gin.New()
	r.GET("/info", qBitTorrentsInfoHandler(dtorrent.NewStats(), s, who, "/mnt"))
	r.POST("/delete", qBitTorrentsDeleteHandler(s, who))
	send := func(req *http.Request, app, sid string) {
		req.Header.Set("User-Agent", app)
		if sid != "" {
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid})
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
	}
	list := func(app, sid, query string) {
		send(httptest.NewRequest(http.MethodGet, "/info"+query, http.NoBody), app, sid)
	}
	list("Radarr", "a", "?category=films")
	list("Radarr", "b", "?category=films-4k")
	list("Sonarr", "", "?category=shows")
	list("Radarr", "a", "?category=films")
	list("Radarr", "a", "")
	list("ui", "", "?category=films")
	list("ui", "", "?category=shows")
	for _, by := range [][2]string{{"Radarr", "a"}, {"Radarr", "b"}, {"Sonarr", ""}, {"ui", ""}, {"new", ""}} {
		send(postForm("/delete", url.Values{"hashes": {"aa"}}), by[0], by[1])
	}
	require.Equal(t, []string{"films", "films-4k", "shows", "", ""}, s.removedFor)
}

// countingTorrent counts how often the client is asked for all its pieces.
type countingTorrent struct {
	*infoTorrent
	asked int
}

func (t *countingTorrent) PieceStateRuns() torrent.PieceStateRuns {
	t.asked++
	return nil
}

// Apps poll these every few seconds, and going through every piece of every torrent takes a while.
func TestQBitTorrents_PollingLeavesThePiecesAlone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ss := dtorrent.NewStats()
	tor := &countingTorrent{infoTorrent: sizedTorrent(1, 0)}
	ss.AddRoute("films")
	ss.Add("films", tor)
	r := gin.New()
	s := &mockTorrentService{}
	r.GET("/info", qBitTorrentsInfoHandler(ss, s, newAskers(), "/mnt"))
	r.GET("/categories", qBitTorrentsCategoriesHandler(newCategoryStore(), nil, ss, "/mnt"))
	r.GET("/maindata", qBitSyncMaindataHandler(ss, s, session{speed: dtorrent.NewSpeed("")}, newCategoryStore(), nil, "/mnt"))
	for _, p := range []string{"/info", "/info?category=films", "/categories", "/maindata"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, http.NoBody))
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), "films", p)
	}
	require.Zero(t, tor.asked)
}

// Setting the location to a place in the mount says that a torrent is to stream, and whose it is.
func TestQBitTorrentSetLocation_KnowsThePlacesInTheMount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const a, b, unknown = "aa", "bb", "cc"
	for _, c := range []struct {
		location, category, hashes string
		streamed, saved            []string
	}{
		{"/mnt/films", "", a + "|" + b, []string{a + " films"}, []string{b}},
		{"/mnt/films/", "films-4k", a, []string{a + " films"}, nil},
		{"/mnt/films-4k", "", a, []string{a + " films-4k"}, nil},
		{"/mnt", "films-4k", a, []string{a + " films-4k"}, nil},
		{"/mnt", "", a + "|" + b, []string{a + " ", b + " "}, nil},
		{"/mnt", "other", b, []string{b + " "}, nil},
		{"/mnt/other", "", a, nil, []string{a}},
		{"/mnt/films/x", "", a, nil, []string{a}},
		{"/mnt", "", unknown, nil, []string{unknown}},
	} {
		s := &mockTorrentService{routes: map[string][]string{a: {"films", "films-4k"}, b: {"shows"}}}
		var saved []string
		s.setLocationFunc = func(h []string, _ string) error { saved = h; return nil }
		who := newAskers()
		r := gin.New()
		r.GET("/info", qBitTorrentsInfoHandler(dtorrent.NewStats(), s, who, "/mnt"))
		r.POST("/setLocation", qBitTorrentsSetLocationHandler(s, who, "/mnt"))
		if c.category != "" {
			r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/info?category="+c.category, http.NoBody))
		}
		req := httptest.NewRequest(http.MethodPost, "/setLocation", strings.NewReader(url.Values{"hashes": {c.hashes}, "location": {c.location}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, c.streamed, s.streamed, "%+v", c)
		require.Equal(t, c.saved, saved, "%+v", c)
	}
}

// An app that lists the folder before the files are chosen would import all of them.
func TestQBitTorrent_Settling(t *testing.T) {
	tor := sizedTorrent(1, 0)
	ts := &dtorrent.TorrentStats{Hash: tor.hash.HexString(), Settling: true}
	q := newQBitTorrent(tor, ts, "tv", "/mnt", nil)
	require.Equal(t, "downloading", q.State)
	require.Zero(t, q.Progress)
	require.Equal(t, []int64{1 << 30, 1 << 30, 0, -1, qBitNoEta}, []int64{q.Size, q.AmountLeft, q.Completed, q.CompletionOn, q.Eta})
	require.True(t, qBitFilterMatches("downloading", q.State))

	ts.Settling = false
	q = newQBitTorrent(tor, ts, "tv", "/mnt", nil)
	require.Equal(t, "uploading", q.State)
	require.InDelta(t, 1, q.Progress, 0)
	require.Zero(t, q.AmountLeft)
}
