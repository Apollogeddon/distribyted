package http

import (
	"fmt"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/gin-gonic/gin"

	"github.com/Apollogeddon/distribyted/internal/config"
	"github.com/Apollogeddon/distribyted/internal/torrent"
)

// The dashboard's figures and speed chart are rendered on the server and refreshed every two
// seconds. The chart is an SVG drawn from the last minute of speeds, which distribyted keeps
// while someone is looking at it.

const (
	historyLen      = 30
	historyInterval = 2 * time.Second
	// chart coordinates: the SVG stretches to its box, and lines keep their width
	chartW, chartH = 300.0, 100.0
)

type dashboardStats struct {
	// Verdict sums up the streams in a sentence; Problem, when there is one, names the first
	// stream in trouble.
	Verdict, Problem string
	Down, Up         string
	Streams, Waiting int
	// Needs is what someone has to look at; StuckTotal counts every torrent with no peers, of
	// which it holds the first few.
	Needs      []needView
	StuckTotal int
	// Torrents counts every torrent; ShortOfPeers those settled with fewer than two seeders.
	Torrents, ShortOfPeers int
	// Links counts the links to files; LinksWaiting and LinksMissing those that need a look.
	Links, LinksWaiting, LinksMissing int
	CacheUsed                         string
	CacheCapacity                     string
	CachePercent                      int
	HasCache                          bool
	Chart                             chartView
	Playing                           []playingView
	// Routes are the ones a torrent can be added to.
	Routes []string
}

// needView is something wrong, in a word or two, and the one thing to do about it: look for a
// torrent's peers, or go to where the rest is.
type needView struct {
	ID, Title, Label string
	TorrentHref      string
	Href, Action     string
}

// Empty reports whether there's nothing here yet. Links without torrents are waiting for them
// to load, so they don't make a new server.
func (s dashboardStats) Empty() bool { return s.Torrents == 0 && s.Links == 0 && s.Streams == 0 }

type speedSample struct {
	at       time.Time
	down, up int64
}

// speedHistory is the last minute of overall speeds, a sample per refresh. Several open
// dashboards share it: a refresh sooner than the interval adds nothing.
type speedHistory struct {
	mu      sync.Mutex
	samples []speedSample
}

func (h *speedHistory) add(s speedSample) []speedSample {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := len(h.samples); n > 0 && s.at.Sub(h.samples[n-1].at) < historyInterval*3/4 {
		h.samples[n-1].down, h.samples[n-1].up = s.down, s.up
	} else {
		h.samples = append(h.samples, s)
	}
	// a gap means nobody was watching; the old line would join across it
	if n := len(h.samples); n > 1 && s.at.Sub(h.samples[n-2].at) > historyInterval*historyLen {
		h.samples = h.samples[n-1:]
	}
	if len(h.samples) > historyLen {
		h.samples = h.samples[len(h.samples)-historyLen:]
	}
	return append([]speedSample(nil), h.samples...)
}

type chartView struct {
	DownLine, UpLine, DownArea string
	// Ticks label the gridlines, from the top.
	Ticks []chartTick
	Label string
}

type chartTick struct {
	Y     float64 // 0–100, from the top
	Label string
}

func (t chartTick) Top() string { return fmt.Sprintf("%.2f%%", t.Y) }

func newChartView(samples []speedSample) chartView {
	var peak int64
	for _, s := range samples {
		peak = max(peak, s.down, s.up)
	}
	top := niceRate(peak)
	cv := chartView{Ticks: []chartTick{
		{Y: 0, Label: rate(top, 1)},
		{Y: 50, Label: rate(top/2, 1)},
		{Y: 100, Label: "0 B/s"},
	}}
	if len(samples) < 2 {
		return cv
	}

	step := chartW / float64(historyLen-1)
	x0 := chartW - float64(len(samples)-1)*step
	point := func(i int, v int64) string {
		y := chartH - float64(v)/float64(top)*chartH
		return fmt.Sprintf("%.1f,%.1f", x0+float64(i)*step, y)
	}
	var down, up []string
	for i, s := range samples {
		down = append(down, point(i, s.down))
		up = append(up, point(i, s.up))
	}
	cv.DownLine = "M" + strings.Join(down, " L")
	cv.UpLine = "M" + strings.Join(up, " L")
	cv.DownArea = fmt.Sprintf("%s L%.1f,%.1f L%.1f,%.1f Z", cv.DownLine, chartW, chartH, x0, chartH)
	last := samples[len(samples)-1]
	cv.Label = fmt.Sprintf("Speed over the last minute. Now %s down and %s up.", rate(last.down, 1), rate(last.up, 1))
	return cv
}

// niceRate is the round figure at the top of the chart: 1, 2 or 5 times a power of ten of
// a binary unit, at least 1 KiB/s.
func niceRate(peak int64) int64 {
	unit := int64(1)
	for peak >= unit*1024 {
		unit *= 1024
	}
	for _, m := range []int64{1, 2, 5, 10, 20, 50, 100, 200, 500, 1024} {
		if peak <= m*unit {
			return max(m*unit, 1024)
		}
	}
	return max(peak, 1024)
}

func newDashboardStats(fc *torrent.PieceCache, ss *torrent.Stats, h *speedHistory, svc torrentService, cfs containerFS, waiting func() []string) dashboardStats {
	s := speedSample{at: time.Now()}
	if ss != nil {
		g := ss.GlobalStats()
		if g.TimePassed > 0 {
			s.down = int64(float64(g.DownloadedBytes) / g.TimePassed)
			s.up = int64(float64(g.UploadedBytes) / g.TimePassed)
		}
	}
	st := dashboardStats{Down: rate(s.down, 1), Up: rate(s.up, 1), Playing: newPlayingViews(ss, svc, s.at)}
	if h != nil {
		st.Chart = newChartView(h.add(s))
	}

	st.Streams = len(st.Playing)
	troubled := map[string]bool{}
	for _, p := range st.Playing {
		if p.Status.Level == "warn" {
			st.Waiting++
			troubled[p.TorrentHref] = true
			if st.Problem == "" {
				st.Problem = p.Title + map[string]string{"Waiting for data": " is waiting for data.", noPeersLabel: " has no peers left."}[p.Status.Label]
			}
		}
	}
	st.Verdict = verdict(st.Streams)

	if ss != nil {
		var alone []torrentView
		for _, ts := range ss.Brief() {
			st.Torrents++
			settled := time.Duration(ts.AgeSeconds*float64(time.Second)) >= seederGrace
			if !settled || ts.Seeders > 1 {
				continue
			}
			st.ShortOfPeers++
			if ts.Peers > 0 {
				continue
			}
			// the brief figures don't say how much of it is here
			if full, err := ss.Stats(ts.Hash); err == nil {
				if tv := newTorrentView(ss.GetRouteFromHash(ts.Hash), full); tv.Stuck && !troubled[tv.Href] {
					alone = append(alone, tv)
				}
			}
		}
		st.addStuck(alone, torrentTitles(svc))
	}
	if svc != nil {
		lp := newLinksPageFor(svc, ss, cfs, waiting, "", "")
		for _, l := range lp.Links {
			if !l.IsDir && !l.IsFile {
				st.Links++
			}
		}
		st.LinksWaiting, st.LinksMissing = lp.Waiting, lp.Missing
		if lp.Missing > 0 {
			st.Needs = append(st.Needs, needView{ID: "need-links", Title: countOf(lp.Missing, "link"), Label: "Missing", Href: "/links?show=attention", Action: "Show"})
		}
	}
	if n := abandonedSince(s.at.Add(-abandonedWindow)); n > 0 {
		st.Needs = append(st.Needs, needView{ID: "need-reads", Title: countOf(n, "read"), Label: "Gave up in the last hour", Href: "/logs?level=error", Action: "See the errors"})
	}

	if fc != nil {
		info := fc.Info()
		st.HasCache = info.Capacity > 0
		st.CacheUsed = humanize.IBytes(uint64(max(info.Filled, 0)))
		st.CacheCapacity = humanize.IBytes(uint64(max(info.Capacity, 0)))
		if info.Capacity > 0 {
			st.CachePercent = int(min(info.Filled*100/info.Capacity, 100))
		}
	}
	return st
}

// addStuck lists the newest few torrents with no peers, by the names in titles.
func (s *dashboardStats) addStuck(ts []torrentView, titles map[string]libraryName) {
	sortTorrents(ts, "newest")
	s.StuckTotal = len(ts)
	for _, t := range ts[:min(maxStuck, len(ts))] {
		t.Library = titles[torrentKey(path.Join("/", t.Route, t.Name))]
		s.Needs = append(s.Needs, needView{ID: "need-" + t.Hash, Title: t.Title(), Label: noPeersLabel, TorrentHref: t.Href})
	}
}

var numberWords = []string{"No", "One", "Two", "Three", "Four", "Five", "Six", "Seven", "Eight", "Nine"}

// verdict is the sentence the dashboard opens with.
func verdict(streams int) string {
	switch {
	case streams == 0:
		return "Nothing is playing."
	case streams < len(numberWords):
		return numberWords[streams] + " stream" + plural(streams) + " playing."
	}
	return fmt.Sprintf("%d streams playing.", streams)
}

// LinksNote says which links need a look, or that none do.
func (s dashboardStats) LinksNote() string {
	switch {
	case s.LinksWaiting > 0 && s.LinksMissing > 0:
		return fmt.Sprintf("%d waiting, %d missing", s.LinksWaiting, s.LinksMissing)
	case s.LinksWaiting > 0:
		return fmt.Sprintf("%d waiting", s.LinksWaiting)
	case s.LinksMissing > 0:
		return fmt.Sprintf("%d missing", s.LinksMissing)
	}
	if s.Links == 0 {
		return "None yet"
	}
	return "All in place"
}

func (s dashboardStats) CacheWidth() string { return fmt.Sprintf("width: %d%%", s.CachePercent) }

var dashboardHandler = func(conf *config.Root, fc *torrent.PieceCache, ss *torrent.Stats, h *speedHistory, s torrentService, cfs containerFS, waiting func() []string) gin.HandlerFunc {
	return func(c *gin.Context) {
		st := newDashboardStats(fc, ss, h, s, cfs, waiting)
		st.Routes = routeNames(conf, ss)
		render(c, http.StatusOK, dashboardView(st))
	}
}

var dashboardStatsHandler = func(conf *config.Root, fc *torrent.PieceCache, ss *torrent.Stats, h *speedHistory, s torrentService, cfs containerFS, waiting func() []string) gin.HandlerFunc {
	return func(c *gin.Context) {
		st := newDashboardStats(fc, ss, h, s, cfs, waiting)
		if st.Empty() {
			st.Routes = routeNames(conf, ss)
		}
		render(c, http.StatusOK, dashboardStatsView(st))
	}
}
