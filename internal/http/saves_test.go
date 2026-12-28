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

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

func TestQBitTorrent_SavedToDisk(t *testing.T) {
	tor := sizedTorrent(1, 0)
	hash := tor.hash.HexString()
	ts := &dtorrent.TorrentStats{Hash: hash, Added: time.Unix(1000, 0)}
	show := func(k dtorrent.Kept) qBitTorrent {
		k.Hash = hash
		return newQBitTorrent(tor, ts, "films", "/mnt", nil, map[string]dtorrent.Kept{hash: k})
	}
	saved := filepath.Join("/disk", "Film.1")

	q := show(dtorrent.Kept{Location: "/disk", Size: 1000, Done: 250})
	require.Equal(t, "moving", q.State)
	require.Equal(t, "/mnt/films", q.SavePath, "the old place until it's done")
	require.InDelta(t, 0.25, q.Progress, 0)
	require.Equal(t, []int64{1000, 1 << 30, 250, 750, -1}, []int64{q.Size, q.TotalSize, q.Completed, q.AmountLeft, q.CompletionOn})
	require.Equal(t, int64(qBitNoEta), q.Eta)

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
	q = newQBitTorrent(bare, ts, "films", "/mnt", nil, map[string]dtorrent.Kept{hash: {Location: "/disk"}})
	require.Equal(t, "metaDL", q.State)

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
	folders := map[string]string{"films": folder}
	ts := &dtorrent.TorrentStats{Hash: hash, Added: time.Unix(1000, 0)}
	show := func(peers int, k *dtorrent.Kept) qBitTorrent {
		ts.Peers = peers
		keeps := map[string]dtorrent.Kept{}
		if k != nil {
			k.Hash, k.Location = hash, folder
			keeps[hash] = *k
		}
		return newQBitTorrent(tor, ts, "films", "/mnt", folders, keeps)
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

	q := show(1, nil)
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
	r.POST("/delete", qBitTorrentsDeleteHandler(s))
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
