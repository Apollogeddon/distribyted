package http

import (
	"cmp"
	"fmt"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/gin-gonic/gin"

	"github.com/Apollogeddon/distribyted/internal/config"
	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/Apollogeddon/distribyted/internal/torrent"
)

// The dashboard says at a glance whether it's working, what's playing and what needs someone.
// It's rendered on the server and refreshed every two seconds. The chart is an SVG drawn from the last minute of speeds, which distribyted keeps
// while someone is looking at it.

const (
	historyLen      = 30
	historyInterval = 2 * time.Second
	// chart coordinates: the SVG stretches to its box, and lines keep their width
	chartW, chartH = 300.0, 100.0
)

// dashboard is where the dashboard's figures come from. Every open one shares it.
type dashboard struct {
	conf     *config.Root
	fc       *torrent.PieceCache
	ss       *torrent.Stats
	svc      torrentService
	cfs      containerFS
	fusePath string
	opts     handlerOptions
	started  time.Time
	history  speedHistory

	mu    sync.Mutex
	links *linkSnapshot
}

const (
	// linksEvery is how often an open dashboard checks the links again: that goes through
	// every one of them, and the folder it's in.
	linksEvery = 30 * time.Second
	// linksFresh is how old a check can be when the page is opened.
	linksFresh = 2 * time.Second
	// mountGrace is how long the mount has to come up after a start.
	mountGrace = 15 * time.Second
	// maxRecent is how many of the torrents added last are listed.
	maxRecent = 4
)

// linkSnapshot is the links as they were a moment ago, standing in for the service so that a
// refresh doesn't read them all again.
type linkSnapshot struct {
	torrentService
	at      time.Time
	links   map[string]string
	err     error
	titles  map[string]libraryName
	total   int
	missing int
}

func (l *linkSnapshot) ListLinks() (map[string]string, error) { return l.links, l.err }

// linksNow is the links as they were at most maxAge ago.
func (d *dashboard) linksNow(now time.Time, maxAge time.Duration) *linkSnapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.links != nil && now.Sub(d.links.at) < maxAge {
		return d.links
	}
	l := &linkSnapshot{torrentService: d.svc, at: now}
	if d.svc != nil {
		l.links, l.err = d.svc.ListLinks()
		l.titles = torrentTitles(l)
		page := newLinksPageFor(l, d.ss, d.cfs, d.opts.waitingLinks, "", "")
		l.missing = page.Missing
		for _, v := range page.Links {
			if !v.IsDir && !v.IsFile {
				l.total++
			}
		}
	}
	d.links = l
	return l
}

type dashboardStats struct {
	State    stateView
	Down, Up string
	Streams  int
	// Needs is what someone has to look at; StuckTotal counts every torrent with no peers, of
	// which it holds the first few.
	Needs      []needView
	StuckTotal int
	// Torrents counts every torrent, and Size is what those whose metadata has come hold.
	Torrents int
	Size     string
	// Loading counts the torrents a start is still adding, and Unknown those added whose
	// metadata hasn't come.
	Loading, Unknown int
	Links            int
	CacheUsed        string
	CacheCapacity    string
	CachePercent     int
	HasCache         bool
	Fetched          fetchedView
	Chart            chartView
	Playing          []playingView
	// Saves are the torrents being saved to disk, and those saved in the last day; MoreSaves
	// counts the ones that aren't listed.
	Saves     []saveView
	MoreSaves int
	Yielding  bool // some of them wait for what's played
	Recent    []recentView
	// Routes are the ones a torrent can be added to.
	Routes []string
}

// stateView is the line the dashboard opens with: whether it's working and, when something is
// wrong, what, and where to go about it.
type stateView struct {
	Level        string // ok, wait, warn or error
	Text         string
	Href, Action string
}

func (s stateView) Icon() string {
	switch s.Level {
	case "ok":
		return "circle-check"
	case "wait":
		return "clock"
	}
	return "triangle-alert"
}

// problem is something wrong. A minor one leaves the rest working.
type problem struct {
	text         string
	minor        bool
	level        string
	href, action string
}

// newStateView says the first problem in full and counts the others, which Needs you lists.
func newStateView(problems []problem, loading torrent.LoadProgress, streams int) stateView {
	if len(problems) > 0 {
		p := problems[0]
		st := stateView{Level: cmp.Or(p.level, "warn"), Text: p.text, Href: p.href, Action: p.action}
		if p.minor {
			st.Text = "Working, but " + p.text
		}
		switch n := len(problems) - 1; {
		case n == 1:
			st.Text += ", and one other thing needs a look"
		case n > 1:
			st.Text += fmt.Sprintf(", and %d other things need a look", n)
		}
		st.Text += "."
		return st
	}
	if loading.Pending > 0 {
		return stateView{Level: "wait", Text: fmt.Sprintf("Starting: %d of %s loaded.", loading.Total-loading.Pending, countOf(loading.Total, "torrent"))}
	}
	return stateView{Level: "ok", Text: "Working normally. " + verdict(streams)}
}

// needView is something wrong, in a word or two, and the one thing to do about it: look for a
// torrent's peers, or go to where the rest is.
type needView struct {
	ID, Title, Label string
	TorrentHref      string
	Href, Action     string
}

// fetchedView is how much was downloaded in the last day, or since a start less than a day ago.
type fetchedView struct {
	Size, When string
	// Again is the part of it that had been downloaded before, and evicted, or "".
	Again string
}

func newFetchedView(f dfs.FetchStats, now time.Time) fetchedView {
	var day, again int64
	for _, r := range f.Reasons {
		day += r.Day
		again += r.DayAgain
	}
	v := fetchedView{Size: humanize.IBytes(uint64(day)), When: "In the last day"}
	if now.Sub(f.Since) < 24*time.Hour {
		v.When = "Since it started"
	}
	if again > 0 {
		v.Again = humanize.IBytes(uint64(again)) + " of it again"
	}
	return v
}

// recentView is a torrent someone added lately.
type recentView struct {
	ID, Title, Href string
	Size, When      string
}

// Empty reports whether there's nothing here yet. Links without torrents are waiting for them
// to load, so they don't make a new server.
func (s dashboardStats) Empty() bool {
	return s.Torrents == 0 && s.Links == 0 && s.Streams == 0 && s.Loading == 0
}

// TorrentsHref is the Library, with the torrents that need someone first when any does.
func (s dashboardStats) TorrentsHref() string {
	if s.StuckTotal > 0 {
		return "/routes?sort=attention"
	}
	return "/routes"
}

// TorrentsNote says how many torrents don't have their files yet.
func (s dashboardStats) TorrentsNote() string {
	if n := s.Loading + s.Unknown; n > 0 {
		return fmt.Sprintf("%d still loading", n)
	}
	return ""
}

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

// fetched is what was downloaded; a var so tests can stand in.
var fetched = dfs.Fetched

// stats is the dashboard now. opened reads the links again, where a refresh makes do with a
// recent check.
func (d *dashboard) stats(now time.Time, opened bool) dashboardStats {
	maxAge := linksEvery
	if opened {
		maxAge = linksFresh
	}
	links := d.linksNow(now, maxAge)
	st := dashboardStats{Links: links.total, Playing: newPlayingViews(d.ss, links, now), Fetched: newFetchedView(fetched(), now)}
	st.Streams = len(st.Playing)

	var problems []problem
	if d.opts.mounted != nil && !d.opts.mounted() && now.Sub(d.started) >= mountGrace {
		problems = append(problems, problem{
			text: "The mount at " + d.fusePath + " isn't there, so its files can't be opened", level: "error",
			href: "/logs?level=error", action: "See errors",
		})
	}
	troubled := map[string]bool{}
	for _, p := range st.Playing {
		if p.Status.Level != "warn" {
			continue
		}
		troubled[p.TorrentHref] = true
		pr := problem{text: p.Title + " is waiting for data"}
		if p.Status.Label == noPeersLabel {
			pr.text = p.Title + " has no peers left"
		}
		if p.TorrentHref != "" {
			pr.href, pr.action = p.TorrentHref, "See the torrent"
		}
		problems = append(problems, pr)
	}

	saveProblems := d.addSaves(&st, now, links.titles)

	var loading torrent.LoadProgress
	if d.opts.loading != nil {
		loading = d.opts.loading()
	}
	st.Loading = loading.Pending
	problems = append(problems, d.addTorrents(&st, now, links.titles, troubled)...)

	problems = append(problems, saveProblems...)

	need := func(id, title, label, text, href, action string) {
		st.Needs = append(st.Needs, needView{ID: "need-" + id, Title: title, Label: label, Href: href, Action: action})
		problems = append(problems, problem{text: text, minor: true, href: href, action: action})
	}
	if n := loading.Failed; n > 0 {
		what := countOf(n, "torrent")
		need("failed", what, "Didn't load", what+" didn't load", "/logs?level=error", "See errors")
	}
	if n := links.missing; n > 0 {
		what := countOf(n, "link")
		text := what + " have lost their files"
		if n == 1 {
			text = what + " has lost its file"
		}
		need("links", what, "Missing", text, "/links?show=attention", "Show")
	}
	// right after a start they're waiting for torrents still loading
	if d.opts.waitingLinks != nil && loading.Pending == 0 && now.Sub(d.started) >= linksSettle {
		if n := len(d.opts.waitingLinks()); n > 0 {
			what := countOf(n, "link")
			text := what + " are waiting for their torrents"
			if n == 1 {
				text = what + " is waiting for its torrent"
			}
			need("waiting", what, "Waiting for a torrent", text, "/links?show=attention", "Show")
		}
	}
	if n := abandonedSince(now.Add(-abandonedWindow)); n > 0 {
		what := countOf(n, "read")
		need("reads", what, "Gave up in the last hour", what+" gave up waiting in the last hour", "/logs?level=error", "See errors")
	}
	st.State = newStateView(problems, loading, st.Streams)

	if d.fc != nil {
		info := d.fc.Info()
		st.HasCache = info.Capacity > 0
		st.CacheUsed = humanize.IBytes(uint64(max(info.Filled, 0)))
		st.CacheCapacity = humanize.IBytes(uint64(max(info.Capacity, 0)))
		if info.Capacity > 0 {
			st.CachePercent = int(min(info.Filled*100/info.Capacity, 100))
		}
	}
	return st
}

// addTorrents puts the torrents' figures in st, and returns what's wrong with them. Streams
// in troubled are left to Now playing, which names them.
func (d *dashboard) addTorrents(st *dashboardStats, now time.Time, titles map[string]libraryName, troubled map[string]bool) []problem {
	var brief []*torrent.TorrentStats
	if d.ss != nil {
		brief = d.ss.Brief()
	}
	return d.torrentFigures(st, brief, now, titles, troubled)
}

func (d *dashboard) torrentFigures(st *dashboardStats, brief []*torrent.TorrentStats, now time.Time, titles map[string]libraryName, troubled map[string]bool) []problem {
	s := speedSample{at: now}
	var size int64
	var alone, recent []torrentView
	sizes := map[string]int64{}
	settled, peers := 0, 0
	for _, ts := range brief {
		st.Torrents++
		if ts.TimePassed > 0 {
			s.down += int64(float64(ts.DownloadedBytes) / ts.TimePassed)
			s.up += int64(float64(ts.UploadedBytes) / ts.TimePassed)
		}
		if ts.PieceSize == 0 {
			st.Unknown++
		}
		size += ts.Size
		peers += ts.Peers
		if ts.AgeSeconds >= seederGrace.Seconds() {
			settled++
		}
		if !stuck(ts) && ts.Added.IsZero() {
			continue
		}
		tv := newTorrentView(d.routeOf(ts.Hash), ts)
		if tv.Stuck && !troubled[tv.Href] {
			alone = append(alone, tv)
		}
		if !ts.Added.IsZero() {
			sizes[tv.Hash] = ts.Size
			recent = append(recent, tv)
		}
	}
	st.Down, st.Up = rate(s.down, 1), rate(s.up, 1)
	st.Chart = newChartView(d.history.add(s))
	st.Size = humanize.IBytes(uint64(max(size, 0)))

	sortTorrents(recent, "newest")
	for _, t := range recent[:min(maxRecent, len(recent))] {
		t.Library = titles[torrentKey(path.Join("/", t.Route, t.Name))]
		rv := recentView{ID: "recent-" + t.Hash, Title: t.Title(), Href: t.Href, When: humanize.RelTime(t.added, now, "ago", "from now")}
		if n := sizes[t.Hash]; n > 0 {
			rv.Size = humanize.IBytes(uint64(n))
		}
		st.Recent = append(st.Recent, rv)
	}

	// none of several having a peer is the connection's trouble, not each torrent's
	if len(alone) > 1 && peers == 0 && settled == st.Torrents {
		st.StuckTotal = len(alone)
		return []problem{{text: "No torrent has any peers, so only what's cached can play", href: "/logs?level=warn", action: "See activity"}}
	}
	st.addStuck(alone, titles)
	switch len(alone) {
	case 0:
		return nil
	case 1:
		return []problem{{text: st.Needs[0].Title + " has no peers", minor: true, href: alone[0].Href, action: "See the torrent"}}
	}
	return []problem{{text: fmt.Sprintf("%d torrents have no peers", len(alone)), minor: true, href: "/routes?sort=attention", action: "Show them"}}
}

func (d *dashboard) routeOf(hash string) string {
	if d.ss == nil {
		return ""
	}
	return d.ss.GetRouteFromHash(hash)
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

func (s dashboardStats) CacheWidth() string { return fmt.Sprintf("width: %d%%", s.CachePercent) }

var dashboardHandler = func(d *dashboard) gin.HandlerFunc {
	return func(c *gin.Context) {
		st := d.stats(time.Now(), true)
		st.Routes = routeNames(d.conf, d.ss)
		render(c, http.StatusOK, dashboardView(st))
	}
}

var dashboardStatsHandler = func(d *dashboard) gin.HandlerFunc {
	return func(c *gin.Context) {
		st := d.stats(time.Now(), false)
		if st.Empty() {
			st.Routes = routeNames(d.conf, d.ss)
		}
		render(c, http.StatusOK, dashboardStatsView(st))
	}
}
