package http

import (
	"cmp"
	"fmt"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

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
	// Needs are the things only someone can put right.
	Needs []needView
	// Torrents counts every torrent; MayPause those settled with fewer than two people sharing
	// all of them, but somebody.
	Torrents, MayPause int
	// Links counts the links to files; LinksWaiting those whose torrents are still loading.
	Links, LinksWaiting int
	CachePercent        int
	HasCache            bool
	Chart               chartView
	Playing             []playingView
	// Routes are the ones a torrent can be added to.
	Routes []string
}

// needView is something that needs a person, and the one thing to do about it: follow Href, or
// look for people sharing a torrent (FindPeers, the address to ask), which is About.
type needView struct {
	Text             string
	Href, Action     string
	FindPeers, About string
}

// Lead is the sentence the dashboard opens with.
func (s dashboardStats) Lead() string { return cmp.Or(s.Problem, s.Verdict) }

// Aside is how the other streams are, when the lead is about one in trouble.
func (s dashboardStats) Aside() string {
	switch others := s.Streams - 1; {
	case s.Problem == "" && s.Streams == 0 && !s.Empty():
		return "A film or episode shows here while a player streams it."
	case s.Problem == "" || others < 1:
		return ""
	case s.Waiting > 1:
		return countOf(s.Waiting, "stream") + " of " + fmt.Sprint(s.Streams) + " are in trouble."
	case others == 1:
		return "The other stream is fine."
	default:
		return fmt.Sprintf("The other %d streams are fine.", others)
	}
}

// AllClear closes what needs someone, or stands in for it.
func (s dashboardStats) AllClear() string {
	switch {
	case s.MayPause > 0 || s.LinksWaiting > 0:
		if len(s.Needs) > 0 || s.Problem != "" {
			return "Nothing else needs you."
		}
		return "Nothing needs you."
	case len(s.Needs) > 0 || s.Streams > 0:
		return "Everything else is fine."
	}
	return "Everything is fine."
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
		if p.Status.Level != "warn" {
			continue
		}
		st.Waiting++
		troubled[p.TorrentHref] = true
		if st.Problem == "" {
			st.Problem = p.Title + map[string]string{waitingLabel: " is waiting for data.", noPeersLabel: " may stop soon."}[p.Status.Label]
		}
	}
	st.Verdict = verdict(st.Playing)

	if ss != nil {
		var alone []torrentView
		for _, ts := range ss.Brief() {
			st.Torrents++
			if time.Duration(ts.AgeSeconds*float64(time.Second)) < seederGrace || ts.Seeders > 1 {
				continue
			}
			if ts.Peers > 0 {
				st.MayPause++
				continue
			}
			// the brief figures don't say how much of it is here
			full, err := ss.Stats(ts.Hash)
			if err != nil {
				continue
			}
			tv := newTorrentView(ss.GetRouteFromHash(ts.Hash), full)
			if tv.Stuck && !troubled[tv.Href] {
				alone = append(alone, tv)
			}
		}
		if len(alone) > 0 {
			st.Needs = append(st.Needs, needPeers(alone, torrentTitles(svc)))
		}
	}
	if svc != nil {
		lp := newLinksPageFor(svc, ss, cfs, waiting, "", "")
		for _, l := range lp.Links {
			if !l.IsDir && !l.IsFile {
				st.Links++
			}
		}
		st.LinksWaiting = lp.Waiting
		if lp.Missing > 0 {
			text := "A link points to a file that isn't there."
			if lp.Missing > 1 {
				text = fmt.Sprintf("%d links point to files that aren't there.", lp.Missing)
			}
			st.Needs = append(st.Needs, needView{Text: text, Href: "/links?show=attention", Action: "Show me"})
		}
	}
	if n := abandonedSince(s.at.Add(-abandonedWindow)); n > 0 {
		st.Needs = append(st.Needs, needView{Text: gaveUp(n), Href: "/logs?level=error", Action: "See what happened"})
	}

	if fc != nil {
		info := fc.Info()
		st.HasCache = info.Capacity > 0
		if info.Capacity > 0 {
			st.CachePercent = int(min(info.Filled*100/info.Capacity, 100))
		}
	}
	return st
}

// needPeers says nobody is sharing some torrents: by name, with the way to look again, when
// it's only one.
func needPeers(alone []torrentView, titles map[string]libraryName) needView {
	if len(alone) > 1 {
		return needView{Text: fmt.Sprintf("Nobody is sharing %d of your torrents, so they may not play.", len(alone)), Href: "/routes?sort=attention", Action: "Show me"}
	}
	t := alone[0]
	t.Library = titles[torrentKey(path.Join("/", t.Route, t.Name))]
	return needView{Text: "Nobody is sharing " + t.Title() + ", so it may not play.", FindPeers: t.Href + "/peers", About: t.Title()}
}

var numberWords = []string{"No", "One", "Two", "Three", "Four", "Five", "Six", "Seven", "Eight", "Nine"}

func numberWord(n int) string {
	if n < len(numberWords) {
		return numberWords[n]
	}
	return fmt.Sprint(n)
}

// verdict is how the streams are in a sentence, when none is in trouble.
func verdict(ps []playingView) string {
	paused, ahead := 0, 0
	for _, p := range ps {
		switch {
		case p.Status.Level == "wait":
			paused++
		case p.WellAhead:
			ahead++
		}
	}
	all := map[int]string{1: "", 2: "both "}
	each := func(n int) string {
		if w, ok := all[n]; ok {
			return w
		}
		return "all "
	}
	playing := len(ps) - paused
	switch {
	case len(ps) == 0:
		return "Nothing is playing."
	case playing == 0:
		return numberWord(paused) + " stream" + plural(paused) + ", " + each(paused) + "paused."
	}
	out := numberWord(playing) + " stream" + plural(playing) + " playing"
	if ahead == playing {
		out += ", " + each(playing) + "well ahead"
	}
	if paused > 0 {
		out += ". " + numberWord(paused) + " paused"
	}
	return out + "."
}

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
