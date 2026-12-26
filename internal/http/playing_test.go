package http

import (
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

func TestPlayingStatus(t *testing.T) {
	now := time.Now()
	playing := dfs.ReadActivity{Pos: 10, Size: 100, Peers: 4, Ahead: 64 << 20, LastRead: now}
	require.Equal(t, "Playing", playingStatus(playing, now).Label)

	waiting := playing
	waiting.Waiting, waiting.Peers = 12*time.Second, 0
	st := playingStatus(waiting, now)
	require.Equal(t, "Waiting for data", st.Label)
	require.Equal(t, "warn", st.Level)
	require.Contains(t, st.Reason, "12 seconds")
	require.Contains(t, st.Reason, "Nobody is sharing it")

	nopeers := playing
	nopeers.Size, nopeers.Peers, nopeers.Ahead = 1<<30, 0, 1<<20
	st = playingStatus(nopeers, now)
	require.Equal(t, "May stop", st.Label)
	require.Contains(t, st.Reason, "Nobody is sharing it")

	// with the rest of the file cached, peers aren't needed
	nopeers.Pos = 1<<30 - 1<<20
	require.Equal(t, "Playing", playingStatus(nopeers, now).Label)

	alone := playing
	alone.Size, alone.Peers = 1<<30, 1
	st = playingStatus(alone, now)
	require.Equal(t, "ok", st.Level)
	require.Contains(t, st.Reason, "Only one person")
	alone.Pos = 1<<30 - 64<<20
	require.Empty(t, playingStatus(alone, now).Reason, "nobody is needed for what's here")

	paused := playing
	paused.LastRead = now.Add(-10 * time.Second)
	require.Equal(t, "Paused", playingStatus(paused, now).Label)
}

func TestDashboard_NowPlaying(t *testing.T) {
	old := activeReads
	t.Cleanup(func() { activeReads = old })
	activeReads = func() []dfs.ReadActivity { return nil }
	ss := dtorrent.NewStats()
	ss.Add("films", &mockTorrent{hash: metainfo.NewHashFromHex(duneHash), name: "Dune"})
	r, err := NewHandler(nil, ss, nil, nil, nil, nil, "", routesConf("films"), "", nil)
	require.NoError(t, err)
	require.Contains(t, get(r, "/").Body.String(), "Nothing is playing.")

	activeReads = func() []dfs.ReadActivity {
		return []dfs.ReadActivity{{
			Hash: "aa", Path: "Film.2024/film.mkv", Size: 4 << 30, Pos: 1 << 30,
			Rate: 2 << 20, Ahead: 64 << 20, Peers: 7, LastRead: time.Now(), Duration: 2 * time.Hour,
			Cached: []bool{true, false},
		}}
	}
	body := get(r, "/dashboard/stats").Body.String()
	require.Contains(t, body, "One stream playing, well ahead.")
	require.Contains(t, body, "film.mkv")
	require.Contains(t, body, "30:00 of 2:00:00", "a quarter of a 2 h film")
	require.Contains(t, body, "The next 2 minutes are ready.")
	require.Contains(t, body, "Reading 2.0 MiB/s, with 7 people sharing it.")
	require.Contains(t, body, "width: 25%")
	require.Contains(t, body, `<i class="on">`)
	require.Contains(t, body, "Everything else is fine.")
}

// The dashboard names a stream as the library does, and gives a file with no duration, such
// as a book, its place in bytes.
func TestPlayingViews_TitlesAndBytes(t *testing.T) {
	old := activeReads
	t.Cleanup(func() { activeReads = old })
	ss := dtorrent.NewStats()
	ss.Add("radarr", &mockTorrent{hash: metainfo.NewHashFromHex(duneHash), name: "Dune.2021.2160p"})
	activeReads = func() []dfs.ReadActivity {
		return []dfs.ReadActivity{
			{Hash: duneHash, Path: "Dune/dune.mkv", Size: 100, Pos: 10, Peers: 3, LastRead: time.Now(), Duration: time.Hour, Ahead: 0},
			{Hash: duneHash, Path: "Dune/manual.pdf", Size: 40 << 20, Pos: 10 << 20, Rate: 1 << 20, Ahead: 5 << 20, Peers: 3, LastRead: time.Now()},
		}
	}
	svc := &mockTorrentService{listLinksFunc: func() (map[string]string, error) {
		return map[string]string{"movies/Dune (2021)/Dune (2021).mkv": "/radarr/Dune/dune.mkv"}, nil
	}}
	vs := newPlayingViews(ss, svc, time.Now())
	require.Len(t, vs, 2)
	require.Equal(t, "Dune (2021)", vs[0].Title)
	require.Equal(t, "Dune.2021.2160p", vs[0].Source)
	require.Equal(t, "6:00 of 1:00:00", vs[0].Position)
	require.Equal(t, "Nothing is ready ahead.", vs[0].Buffer)
	require.Equal(t, "3 people sharing it.", vs[0].Transfer)
	require.Equal(t, "/routes/radarr/torrents/"+duneHash, vs[0].TorrentHref)

	require.Equal(t, "manual.pdf", vs[1].Title)
	require.Equal(t, "10 MiB of 40 MiB", vs[1].Position)
	require.Equal(t, "The next 5.0 MiB is ready.", vs[1].Buffer)
}

func TestClockAndSpan(t *testing.T) {
	require.Equal(t, "1:02:10", clock(time.Hour+2*time.Minute+10*time.Second))
	require.Equal(t, "14:30", clock(14*time.Minute+30*time.Second))
	require.Equal(t, "56 seconds", span(56*time.Second))
	require.Equal(t, "3 minutes", span(3*time.Minute))
	require.Equal(t, "1 hour 20 minutes", span(80*time.Minute))
	require.Equal(t, "2 hours", span(2*time.Hour))
}

func TestDashboardVerdict(t *testing.T) {
	ahead := playingView{Status: health{Level: "ok"}, WellAhead: true}
	near := playingView{Status: health{Level: "ok"}}
	paused := playingView{Status: health{Level: "wait"}, WellAhead: true}
	for want, ps := range map[string][]playingView{
		"Nothing is playing.":                               nil,
		"One stream playing.":                               {near},
		"One stream playing, well ahead.":                   {ahead},
		"Two streams playing, both well ahead.":             {ahead, ahead},
		"Two streams playing.":                              {ahead, near},
		"Three streams playing, all well ahead.":            {ahead, ahead, ahead},
		"One stream, paused.":                               {paused},
		"Two streams, both paused.":                         {paused, paused},
		"Two streams playing, both well ahead. One paused.": {ahead, paused, ahead},
		"12 streams playing.":                               make([]playingView, 12),
	} {
		require.Equal(t, want, verdict(ps))
	}
}

// The dashboard opens with the first stream in trouble, and counts the torrents and links.
func TestDashboard_Problem(t *testing.T) {
	old := activeReads
	t.Cleanup(func() { activeReads = old })
	activeReads = func() []dfs.ReadActivity {
		return []dfs.ReadActivity{{Path: "Heat/heat.mkv", Size: 100, Pos: 1, Waiting: 20 * time.Second, LastRead: time.Now()}}
	}
	ss := dtorrent.NewStats()
	ss.Add("radarr", &mockTorrent{hash: metainfo.NewHashFromHex(duneHash), name: "Dune"})
	st := newDashboardStats(nil, ss, nil, nil, nil, nil)
	require.Equal(t, "heat.mkv is waiting for data.", st.Lead())
	require.Empty(t, st.Aside(), "it's the only stream")
	require.Equal(t, 1, st.Torrents)
	require.Zero(t, st.MayPause, "a torrent still connecting isn't short of people yet")
	require.Empty(t, st.Needs)
	require.Equal(t, "Everything else is fine.", st.AllClear())

	st.Streams = 3
	require.Equal(t, "The other 2 streams are fine.", st.Aside())
	st.Waiting = 2
	require.Equal(t, "2 streams of 3 are in trouble.", st.Aside())
}

// What needs someone is listed with its one action, and only what's really wrong is.
func TestDashboard_Needs(t *testing.T) {
	stubBanner(t, nil, 2)
	broken := &mockTorrentService{listLinksFunc: func() (map[string]string, error) {
		return map[string]string{"/films/Dune (2021)/Dune.mkv": "/films/Dune/dune.mkv"}, nil
	}}
	cfs, err := dfs.NewContainerFs(map[string]dfs.Filesystem{"/films": dfs.NewMemory()})
	require.NoError(t, err)
	st := newDashboardStats(nil, dtorrent.NewStats(), nil, broken, cfs, nil)
	body := renderToString(t, needsYou(st))
	require.Contains(t, body, "A link points to a file that isn&#39;t there.")
	require.Contains(t, body, `href="/links?show=attention"`)
	require.Contains(t, body, "gave up waiting for data twice in the last hour.")
	require.Contains(t, body, `href="/logs?level=error"`)
	require.Contains(t, body, "Everything else is fine.")

	// one torrent nobody shares is named, with the way to look again; more are a list away
	alone := torrentView{Name: "Dune", Route: "films", Href: "/routes/films/torrents/" + duneHash}
	n := needPeers([]torrentView{alone}, torrentTitles(broken))
	require.Equal(t, "Nobody is sharing Dune (2021), so it may not play.", n.Text)
	require.Contains(t, renderToString(t, needsYou(dashboardStats{Needs: []needView{n}})), `hx-post="`+alone.Href+`/peers"`)
	n = needPeers([]torrentView{alone, alone}, nil)
	require.Contains(t, n.Text, "2 of your torrents")
	require.Equal(t, "/routes?sort=attention", n.Href)

	body = renderToString(t, needsYou(dashboardStats{Torrents: 4, MayPause: 1}))
	require.NotContains(t, body, "Needs you")
	require.Contains(t, body, "Nothing needs you.")
	require.Contains(t, body, "playing may pause")
}

// A new server's dashboard helps add the first torrent rather than calling nothing well.
func TestDashboard_Empty(t *testing.T) {
	page := func(ss *dtorrent.Stats, s torrentService, routes ...string) string {
		r, err := NewHandler(nil, ss, s, nil, nil, nil, "", routesConf(routes...), "", nil)
		require.NoError(t, err)
		body := get(r, "/").Body.String()
		require.Equal(t, strings.Contains(body, "Add your first"), strings.Contains(get(r, "/dashboard/stats").Body.String(), "Add your first"), "a refresh agrees with the page")
		return body
	}

	body := page(dtorrent.NewStats(), nil, "films")
	require.Contains(t, body, "Add your first torrent")
	require.Contains(t, body, `data-open-dialog="add-magnet"`)
	require.Contains(t, body, `<dialog id="add-magnet"`)
	require.Contains(t, body, `<option value="films"`)
	require.NotContains(t, body, "Everything is fine", "there's nothing to be fine yet")

	body = page(dtorrent.NewStats(), nil)
	require.Contains(t, body, "Make somewhere to put torrents")
	require.Contains(t, body, "configuration file")
	require.NotContains(t, body, "add-magnet", "there's no route to add one to")

	ss := dtorrent.NewStats()
	ss.Add("films", &mockTorrent{hash: metainfo.NewHashFromHex(duneHash), name: "Dune"})
	require.NotContains(t, page(ss, nil, "films"), "Add your first")

	// torrents still loading after a restart have their links to show for it
	require.False(t, dashboardStats{Links: 2}.Empty())
}
