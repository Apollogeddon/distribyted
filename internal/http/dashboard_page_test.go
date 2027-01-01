package http

import (
	"fmt"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

func sizedTorrent(n, peers int) *infoTorrent {
	name := fmt.Sprintf("Film.%d", n)
	return &infoTorrent{
		mockTorrent: mockTorrent{
			hash: metainfo.NewHashFromHex(fmt.Sprintf("%040x", n)), name: name,
			stats: torrent.TorrentStats{TorrentGauges: torrent.TorrentGauges{TotalPeers: peers}},
		},
		info: &metainfo.Info{Name: name, PieceLength: 1 << 20, Length: 1 << 30},
	}
}

func TestStateView(t *testing.T) {
	require.Equal(t, stateView{Level: "ok", Text: "Working normally. Nothing is playing."}, newStateView(nil, dtorrent.LoadProgress{Total: 9}, 0))
	require.Equal(t, stateView{Level: "wait", Text: "Starting: 6 of 9 torrents loaded."}, newStateView(nil, dtorrent.LoadProgress{Total: 9, Pending: 3}, 0))

	minor := problem{text: "2 links have lost their files", minor: true, href: "/links", action: "Show"}
	st := newStateView([]problem{minor}, dtorrent.LoadProgress{Pending: 3}, 1)
	require.Equal(t, stateView{Level: "warn", Text: "Working, but 2 links have lost their files.", Href: "/links", Action: "Show"}, st)

	mount := problem{text: "The mount isn't there", level: "error"}
	st = newStateView([]problem{mount, minor, minor}, dtorrent.LoadProgress{}, 1)
	require.Equal(t, "error", st.Level)
	require.Equal(t, "The mount isn't there, and 2 other things need a look.", st.Text)
}

func TestDashboard_Mount(t *testing.T) {
	stubBanner(t, nil, 0)
	up := false
	now := time.Now()
	d := &dashboard{ss: dtorrent.NewStats(), fusePath: "/srv/media", opts: handlerOptions{mounted: func() bool { return up }}, started: now}
	require.Equal(t, "ok", d.stats(now, true).State.Level, "it has a moment to come up")

	st := d.stats(now.Add(mountGrace), true).State
	require.Equal(t, "error", st.Level)
	require.Contains(t, st.Text, "/srv/media")
	require.Equal(t, "/logs?level=error", st.Href)

	up = true
	require.Equal(t, "ok", d.stats(now.Add(mountGrace), true).State.Level)
}

func TestDashboard_Loading(t *testing.T) {
	stubBanner(t, nil, 0)
	now := time.Now()
	progress := dtorrent.LoadProgress{Total: 5, Pending: 4}
	d := &dashboard{ss: dtorrent.NewStats(), started: now.Add(-time.Hour), opts: handlerOptions{
		loading:      func() dtorrent.LoadProgress { return progress },
		waitingLinks: func() []string { return []string{"/films/a.mkv", "/films/b.mkv"} },
	}}
	d.ss.Add("films", &mockTorrent{hash: metainfo.NewHashFromHex(mossHash), name: "Moss"})

	st := d.stats(now, true)
	require.Equal(t, "Starting: 1 of 5 torrents loaded.", st.State.Text)
	require.Equal(t, "5 still loading", st.TorrentsNote(), "4 to add, and one without its metadata")
	require.Empty(t, st.Needs, "the links are waiting for what's still loading")
	require.NotContains(t, renderToString(t, figures(st)), "in all", "no size is known yet")

	progress = dtorrent.LoadProgress{Total: 5, Failed: 2}
	st = d.stats(now, true)
	require.Equal(t, "Working, but 2 torrents didn't load, and one other thing needs a look.", st.State.Text)
	require.Len(t, st.Needs, 2)
	require.Equal(t, "2 links", st.Needs[1].Title)
	require.Equal(t, "Waiting for a torrent", st.Needs[1].Label)
}

func TestDashboard_TorrentFigures(t *testing.T) {
	stubBanner(t, nil, 0)
	d := &dashboard{ss: dtorrent.NewStats()}
	now := time.Now()
	for i := 1; i <= 7; i++ {
		tor := sizedTorrent(i, 3)
		d.ss.Add("films", tor)
		if i <= 6 {
			d.ss.SetAdded(tor.hash.HexString(), now.Add(-time.Duration(i)*time.Hour))
		}
	}
	st := d.stats(now, true)
	require.Equal(t, 7, st.Torrents)
	require.Equal(t, "7.0 GiB", st.Size)
	require.Len(t, st.Recent, maxRecent, "one nobody timed isn't guessed at")
	require.Equal(t, recentView{
		ID: "recent-" + sizedTorrent(1, 0).hash.HexString(), Title: "Film.1", Href: torrentHref("films", sizedTorrent(1, 0).hash.HexString()),
		Size: "1.0 GiB", When: "1 hour ago",
	}, st.Recent[0])
	require.Equal(t, "Film.2", st.Recent[1].Title)
}

// Torrents with no peers are each named, unless none has any: then it's the connection.
func TestDashboard_NoPeers(t *testing.T) {
	stubBanner(t, nil, 0)
	alone := func(brief ...*dtorrent.TorrentStats) (dashboardStats, []problem) {
		var st dashboardStats
		return st, (&dashboard{}).torrentFigures(&st, brief, time.Now(), nil, nil)
	}
	ts := func(n, peers int) *dtorrent.TorrentStats {
		return &dtorrent.TorrentStats{Name: fmt.Sprintf("Film.%d", n), Hash: fmt.Sprintf("%040x", n), Peers: peers, PieceSize: 1 << 20, AgeSeconds: 60}
	}
	_, ps := alone(ts(1, 4), ts(2, 0))
	require.Equal(t, "Film.2 has no peers", ps[0].text)
	_, ps = alone(ts(1, 4), ts(2, 0), ts(3, 0))
	require.Equal(t, "2 torrents have no peers", ps[0].text)
	require.True(t, ps[0].minor)
	_, ps = alone(ts(2, 0), ts(3, 0))
	require.Contains(t, ps[0].text, "No torrent has any peers")
	require.False(t, ps[0].minor)
	young := ts(4, 0)
	young.AgeSeconds = 5
	_, ps = alone(ts(2, 0), ts(3, 0), young)
	require.Contains(t, ps[0].text, "2 torrents", "one still connecting may yet find some")
	_, ps = alone(ts(1, 4), young)
	require.Empty(t, ps)
}

func TestFetchedView(t *testing.T) {
	now := time.Now()
	f := dfs.FetchStats{Since: now.Add(-48 * time.Hour), Reasons: []dfs.FetchCount{{Day: 2 << 30, DayAgain: 1 << 30}, {Day: 1 << 30}}}
	require.Equal(t, fetchedView{Size: "3.0 GiB", When: "In the last day", Again: "1.0 GiB of it again"}, newFetchedView(f, now))
	require.Equal(t, fetchedView{Size: "0 B", When: "Since it started"}, newFetchedView(dfs.FetchStats{Since: now.Add(-time.Hour)}, now))
}

// A refresh doesn't read every link again; opening the page does.
func TestDashboard_LinksReadNowAndThen(t *testing.T) {
	stubBanner(t, nil, 0)
	reads := 0
	svc := &mockTorrentService{listLinksFunc: func() (map[string]string, error) {
		reads++
		return map[string]string{"/films/Moss (2021)/Moss.mkv": "/films/Moss/moss.mkv"}, nil
	}}
	d := &dashboard{ss: dtorrent.NewStats(), svc: svc}
	now := time.Now()
	for i := range 10 {
		require.Equal(t, 1, d.stats(now.Add(time.Duration(i)*2*time.Second), false).Links)
	}
	require.Equal(t, 1, reads)
	d.stats(now.Add(20*time.Second), true)
	require.Equal(t, 2, reads)
	d.stats(now.Add(20*time.Second+linksEvery), false)
	require.Equal(t, 3, reads)
}

// Two streams keep their places whichever was read last.
func TestPlayingViews_KeepTheirOrder(t *testing.T) {
	a := dfs.ReadActivity{Hash: "aa", Path: "Harbour.mkv", Size: 10, Peers: 1}
	b := dfs.ReadActivity{Hash: "bb", Path: "Brazil.mkv", Size: 10, Peers: 1}
	stubBanner(t, []dfs.ReadActivity{a, b}, 0)
	first := newPlayingViews(nil, nil, time.Now())
	stubBanner(t, []dfs.ReadActivity{b, a}, 0)
	require.Equal(t, first, newPlayingViews(nil, nil, time.Now()))
}

func TestSortTorrents_NewestByWhenAdded(t *testing.T) {
	now := time.Now()
	ts := []torrentView{{Name: "untimed", age: 1}, {Name: "old", age: 2, added: now.Add(-time.Hour)}, {Name: "new", age: 9, added: now}}
	sortTorrents(ts, "newest")
	require.Equal(t, []string{"new", "old", "untimed"}, []string{ts[0].Name, ts[1].Name, ts[2].Name})
}

func BenchmarkDashboardRefresh(b *testing.B) {
	old := activeReads
	b.Cleanup(func() { activeReads = old })
	activeReads = func() []dfs.ReadActivity { return nil }
	for _, n := range []int{10, 500} {
		b.Run(fmt.Sprintf("torrents=%d", n), func(b *testing.B) {
			d := &dashboard{ss: dtorrent.NewStats()}
			links := map[string]string{}
			for i := range n {
				d.ss.Add("films", sizedTorrent(i+1, 0))
				links[fmt.Sprintf("/library/Film %d/Film %d.mkv", i, i)] = fmt.Sprintf("/films/Film.%d/film.mkv", i)
			}
			d.svc = &mockTorrentService{listLinksFunc: func() (map[string]string, error) { return links, nil }}
			for b.Loop() {
				d.stats(time.Now(), false)
			}
		})
	}
}

// What's being saved has a heading, which counts those that aren't listed.
func TestDashboard_SavesHeading(t *testing.T) {
	body := renderToString(t, dashboardView(dashboardStats{Torrents: 1, Saves: []saveView{{ID: "save-1", Title: "Moss"}}, MoreSaves: 2}))
	require.Contains(t, body, `id="saves-title"`)
	require.Contains(t, body, "and 2 more")
}
