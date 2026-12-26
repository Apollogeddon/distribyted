package http

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/dustin/go-humanize"
	"github.com/gin-gonic/gin"

	"github.com/Apollogeddon/distribyted/internal/config"
	"github.com/Apollogeddon/distribyted/internal/torrent"
)

// The library's torrents page is rendered on the server: the page and the fragments htmx swaps
// into it come from the same templates.

const (
	// seederGrace withholds the few-seeders warning while a new torrent is still connecting:
	// Seeders counts only confirmed, connected seeders, which takes a while to ramp up.
	seederGrace = 20 * time.Second
	// largePiece is the piece size above which a read waits noticeably for its first piece.
	largePiece = 4 << 20
)

type routesPage struct {
	Title  string
	Routes []routeView
	// Query and Sort narrow and order the torrents (routesSorts); TableURL keeps them when
	// the list refreshes.
	Query, Sort string
	TableURL    string
	Sorts       []sortOption
	// Shown and Total count the torrents matching Query, and all of them.
	Shown, Total int
	// Stuck are the first few torrents that have no peers, whatever the search; StuckTotal
	// counts them all.
	Stuck      []torrentView
	StuckTotal int
	// Names is every route a torrent can be added to: the configured ones and any that
	// only exist because a torrent was added to them.
	Names []string
}

type routeView struct {
	Name     string
	Torrents []torrentView
	// Total is how many torrents the route has, matching Query or not.
	Total int
}

type sortOption struct {
	Value, Label string
	Selected     bool
}

// routesSorts are the orders the torrents page offers, the first the default.
var routesSorts = []sortOption{
	{Value: "name", Label: "Name"},
	{Value: "active", Label: "Most active"},
	{Value: "attention", Label: "Needs attention first"},
	{Value: "newest", Label: "Newest"},
}

// healthRank orders health for the attention sort: problems first.
var healthRank = map[string]int{"warn": 0, "wait": 1, "ok": 2}

type torrentView struct {
	// ID keeps each row's element the same from one refresh to the next.
	ID, DeleteURL     string
	Href              string // the torrent's own page
	Route, Name, Hash string
	Library           libraryName
	Stuck             bool // it has no peers
	Down, Up          string
	Peers, Seeders    int
	PieceSize         string
	// bytes a second each way
	down, up float64
	// for sorting: bytes a second moved, and seconds since added
	activity float64
	age      float64
	// Pieces is empty until the torrent's metadata arrives.
	Pieces   []pieceSegment
	Progress string
	Health   health
	started  bool // some of it is here
}

// Title is what the library calls the torrent, or its own name.
func (t torrentView) Title() string { return cmp.Or(t.Library.Title, t.Name) }

// activeRate is the least that counts as downloading or sharing: keeping in touch with others
// takes a little all the time.
const activeRate = 1 << 10

// Speed is what's moving, or "" when nothing much is.
func (t torrentView) Speed() string {
	switch {
	case t.down >= activeRate:
		return "Downloading " + t.Down
	case t.up >= activeRate:
		return "Sharing " + t.Up
	}
	return ""
}

// Status is how the torrent is, in a sentence.
func (t torrentView) Status() string {
	if t.Stuck {
		return t.StuckReason()
	}
	return t.Health.Sentence()
}

func (t torrentView) StatusLevel() string {
	if t.Stuck {
		return "warn"
	}
	return t.Health.Level
}

func (t torrentView) DeleteQuestion() string {
	return "Delete “" + t.Title() + "” from " + t.Route + "? Its files disappear from every mount, and links to them stop working."
}

// StuckReason says what having nobody share it means for the torrent.
func (t torrentView) StuckReason() string {
	switch {
	case len(t.Pieces) == 0:
		return "Nobody has sent its list of files yet, so it can't play."
	case !t.started:
		return "Nobody is sharing it, so it can't play yet."
	}
	return "Nobody is sharing it, so only what's already here will play."
}

// attention orders torrents for the attention sort: those nobody shares, then by health.
func (t torrentView) attention() int {
	if t.Stuck {
		return -1
	}
	return healthRank[t.Health.Level]
}

type pieceSegment struct {
	Class string
	Width string
	Label string
}

// health is a torrent's or a stream's state: a word or two and, when it isn't fine, the reason.
type health struct {
	Level  string // ok, wait or warn
	Label  string
	Reason string
	// Note is something worth knowing that isn't a fault.
	Note string
}

// Sentence is the reason when there's something wrong, and the state when there isn't.
func (h health) Sentence() string {
	if h.Level == "warn" && h.Reason != "" {
		return h.Reason
	}
	return h.Label + "."
}

var pieceClasses = map[torrent.PieceStatus][2]string{
	torrent.Checking: {"piece-checking", "checking"},
	torrent.Partial:  {"piece-partial", "partly downloaded"},
	torrent.Complete: {"piece-complete", "downloaded"},
	torrent.Waiting:  {"piece-waiting", "not downloaded"},
	torrent.Error:    {"piece-error", "failed"},
}

func newRoutesPage(conf *config.Root, ss *torrent.Stats) routesPage {
	return newRoutesPageFor(conf, ss, nil, "", "")
}

// routeNames are the routes a torrent can be added to.
func routeNames(conf *config.Root, ss *torrent.Stats) []string {
	return newRoutesPage(conf, ss).Names
}

// newRoutesPageFor lists the torrents whose name holds every word of query, ignoring case,
// in the order sortBy names (routesSorts). titles are the names the library has for them
// (torrentTitles).
func newRoutesPageFor(conf *config.Root, ss *torrent.Stats, titles map[string]libraryName, query, sortBy string) routesPage {
	byName := map[string]*routeView{}
	var names []string
	add := func(name string) *routeView {
		if rv, ok := byName[name]; ok {
			return rv
		}
		rv := &routeView{Name: name}
		byName[name] = rv
		names = append(names, name)
		return rv
	}

	if conf != nil {
		for _, r := range conf.Routes {
			add(r.Name)
		}
	}
	if ss != nil {
		for _, rs := range ss.RoutesStats() {
			rv := add(rs.Name)
			for _, ts := range rs.TorrentStats {
				tv := newTorrentView(rs.Name, ts)
				tv.Library = titles[torrentKey(path.Join("/", rs.Name, ts.Name))]
				rv.Torrents = append(rv.Torrents, tv)
			}
		}
	}

	sort.Strings(names)
	query = strings.TrimSpace(query)
	if !slices.ContainsFunc(routesSorts, func(o sortOption) bool { return o.Value == sortBy }) {
		sortBy = routesSorts[0].Value
	}
	page := routesPage{Title: "Library", Names: names, Query: query, Sort: sortBy}
	page.TableURL = "/routes/table?" + url.Values{"q": {query}, "sort": {sortBy}}.Encode()
	for _, o := range routesSorts {
		o.Selected = o.Value == sortBy
		page.Sorts = append(page.Sorts, o)
	}
	words := strings.Fields(strings.ToLower(query))
	for i, n := range names {
		rv := *byName[n]
		rv.Total = len(rv.Torrents)
		page.Total += rv.Total
		var kept []torrentView
		for _, t := range rv.Torrents {
			t.ID = fmt.Sprintf("torrent-%d-%s", i, t.Hash)
			if t.Stuck {
				page.Stuck = append(page.Stuck, t)
			}
			if matchesWords(t.Title()+" "+t.Name+" "+t.Hash, words) {
				kept = append(kept, t)
			}
		}
		sortTorrents(kept, sortBy)
		rv.Torrents = kept
		page.Shown += len(kept)
		// a search shows only the routes it found something in
		if len(words) > 0 && len(kept) == 0 {
			continue
		}
		page.Routes = append(page.Routes, rv)
	}
	sortTorrents(page.Stuck, "newest")
	page.StuckTotal = len(page.Stuck)
	page.Stuck = page.Stuck[:min(maxStuck, page.StuckTotal)]
	return page
}

// Filtered reports whether a search is narrowing the list.
func (p routesPage) Filtered() bool { return p.Query != "" }

func matchesWords(s string, words []string) bool {
	s = strings.ToLower(s)
	for _, w := range words {
		if !strings.Contains(s, w) {
			return false
		}
	}
	return true
}

func sortTorrents(ts []torrentView, by string) {
	slices.SortStableFunc(ts, func(a, b torrentView) int {
		switch by {
		case "active":
			if c := cmp.Compare(b.activity, a.activity); c != 0 {
				return c
			}
		case "attention":
			if c := cmp.Compare(a.attention(), b.attention()); c != 0 {
				return c
			}
		case "newest":
			if c := cmp.Compare(a.age, b.age); c != 0 {
				return c
			}
		}
		return strings.Compare(strings.ToLower(a.Title()), strings.ToLower(b.Title()))
	})
}

func newTorrentView(route string, ts *torrent.TorrentStats) torrentView {
	tv := torrentView{
		DeleteURL: torrentHref(route, ts.Hash),
		Href:      torrentHref(route, ts.Hash),
		Route:     route,
		Name:      ts.Name,
		Hash:      ts.Hash,
		Down:      rate(ts.DownloadedBytes, ts.TimePassed),
		Up:        rate(ts.UploadedBytes, ts.TimePassed),
		Peers:     ts.Peers,
		Seeders:   ts.Seeders,
		PieceSize: humanize.IBytes(uint64(max(ts.PieceSize, 0))),
		age:       ts.AgeSeconds,
		Stuck:     stuck(ts),
	}
	if ts.TimePassed > 0 {
		tv.down, tv.up = float64(ts.DownloadedBytes)/ts.TimePassed, float64(ts.UploadedBytes)/ts.TimePassed
		tv.activity = tv.down + tv.up
	}

	if ts.TotalPieces == 0 || len(ts.PieceChunks) == 0 {
		tv.Health = health{Level: "wait", Label: "Getting its list of files"}
		return tv
	}

	complete, start := 0, 0
	for _, c := range ts.PieceChunks {
		cls, ok := pieceClasses[c.Status]
		if !ok {
			cls = [2]string{"piece-waiting", string(c.Status)}
		}
		if c.Status == torrent.Complete {
			complete += c.NumPieces
		}
		tv.started = tv.started || c.Status == torrent.Complete || c.Status == torrent.Partial
		tv.Pieces = append(tv.Pieces, pieceSegment{
			Class: cls[0],
			Width: fmt.Sprintf("%.4f%%", float64(c.NumPieces)*100/float64(ts.TotalPieces)),
			Label: fmt.Sprintf("Pieces %d–%d %s", start, start+c.NumPieces-1, cls[1]),
		})
		start += c.NumPieces
	}
	tv.Progress = fmt.Sprintf("%d%% · %s of %s pieces", complete*100/ts.TotalPieces,
		humanize.Comma(int64(complete)), humanize.Comma(int64(ts.TotalPieces)))

	if complete == ts.TotalPieces {
		// it plays whoever is sharing it
		tv.Stuck = false
		tv.Health = health{Level: "ok", Label: "Ready to play, as all of it is here"}
		return tv
	}
	tv.Health = torrentHealth(ts)
	return tv
}

// torrentHealth is how well a torrent is shared. Large pieces are a fact about the torrent, not a
// fault in who shares it: they're noted, but don't make it need attention.
func torrentHealth(ts *torrent.TorrentStats) health {
	h := health{Level: "ok", Label: "Ready to stream"}
	settled := time.Duration(ts.AgeSeconds*float64(time.Second)) >= seederGrace
	switch {
	case !settled && ts.Seeders < 2:
		h = health{Level: "wait", Label: "Just added, and finding people who share it"}
	case settled && ts.Peers == 0:
		h = health{Level: "warn", Label: "Nobody shares it", Reason: "Nobody is sharing it, so no more of it can download."}
	case ts.Seeders == 0:
		h = health{Level: "warn", Label: "May pause", Reason: "Nobody is sharing all of it, so it may pause."}
	case ts.Seeders == 1:
		h = health{Level: "warn", Label: "May pause", Reason: "Only one person is sharing all of it, so it may pause."}
	}
	if ts.PieceSize > largePiece {
		h.Note = fmt.Sprintf("Pieces are %s, so the first read of each part of a file waits longer. 1 MiB or less starts faster.", humanize.IBytes(uint64(ts.PieceSize)))
	}
	return h
}

func rate(bytes int64, seconds float64) string {
	if seconds <= 0 || bytes <= 0 {
		return "0 B/s"
	}
	return humanize.IBytes(uint64(float64(bytes)/seconds)) + "/s"
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

var routesHandler = func(conf *config.Root, ss *torrent.Stats, s torrentService) gin.HandlerFunc {
	return func(c *gin.Context) {
		render(c, http.StatusOK, routesView(newRoutesPageFor(conf, ss, torrentTitles(s), c.Query("q"), c.Query("sort"))))
	}
}

// routesTableHandler renders just the routes, which the page polls. The search form asks for
// them with push set, and gets the page's own address back for the address bar, so a search
// survives a reload.
var routesTableHandler = func(conf *config.Root, ss *torrent.Stats, s torrentService) gin.HandlerFunc {
	return func(c *gin.Context) {
		page := newRoutesPageFor(conf, ss, torrentTitles(s), c.Query("q"), c.Query("sort"))
		if c.Query("push") != "" {
			c.Header("HX-Push-Url", "/routes?"+url.Values{"q": {page.Query}, "sort": {page.Sort}}.Encode())
		}
		render(c, http.StatusOK, routesTable(page))
	}
}

type addMagnetForm struct {
	Names  []string
	Route  string
	Magnet string
	Error  string
}

// routesAddHandler adds a magnet from the page's form. A problem re-renders the form with
// the message under the field (422, which the page's htmx config swaps in); success
// returns an empty form and tells the page to close the dialog and refresh the routes.
var routesAddHandler = func(conf *config.Root, ss *torrent.Stats, s torrentService) gin.HandlerFunc {
	return func(c *gin.Context) {
		form := addMagnetForm{
			Names:  routeNames(conf, ss),
			Route:  c.PostForm("route"),
			Magnet: strings.TrimSpace(c.PostForm("magnet")),
		}
		fail := func(msg string) {
			form.Error = msg
			render(c, http.StatusUnprocessableEntity, magnetFormView(form))
		}

		switch {
		case !strings.HasPrefix(form.Magnet, "magnet:?"):
			fail("Paste a magnet link: it starts with magnet:?")
			return
		case config.ValidateRouteName(form.Route) != nil:
			fail("Choose where to put it.")
			return
		}
		if err := s.AddMagnet(form.Route, form.Magnet); err != nil {
			fail("Couldn't add it: " + err.Error())
			return
		}

		triggerEvents(c, map[string]any{
			"routes-changed": true,
			"close-dialog":   "add-magnet",
			"toast":          toast{Level: "success", Message: "Added to " + form.Route + "."},
		})
		render(c, http.StatusOK, magnetFormView(addMagnetForm{Names: form.Names, Route: form.Route}))
	}
}

var routesDeleteHandler = func(s torrentService) gin.HandlerFunc {
	return func(c *gin.Context) {
		route, hash := c.Param("route"), strings.ToLower(c.Param("hash"))
		if err := s.RemoveFromHash(route, hash); err != nil {
			c.String(http.StatusInternalServerError, "Couldn't delete the torrent: %s", err)
			return
		}
		// from the torrent's own page, which is gone now, back to the library
		if c.Query("redirect") != "" {
			c.Header("HX-Redirect", "/routes")
		}
		triggerEvents(c, map[string]any{
			"routes-changed": true,
			"toast":          toast{Level: "success", Message: "Torrent deleted."},
		})
		c.Status(http.StatusOK)
	}
}

type toast struct {
	Level   string `json:"level"`
	Message string `json:"message"`
}

// triggerEvents has htmx fire these events on the page once it has the response.
func triggerEvents(c *gin.Context, events map[string]any) {
	if b, err := jsonString(events); err == nil {
		c.Header("HX-Trigger", b)
	}
}

// jsonString encodes v for a response header. Browsers read header bytes as Latin-1, so
// everything past ASCII is written as a \u escape, which JSON.parse turns back into the
// character: a “ or an é in a name would otherwise arrive garbled.
func jsonString(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	for _, r := range string(b) {
		switch {
		case r < utf8.RuneSelf:
			sb.WriteRune(r)
		case r > 0xffff:
			r1, r2 := utf16.EncodeRune(r)
			fmt.Fprintf(&sb, "\\u%04x\\u%04x", r1, r2)
		default:
			fmt.Fprintf(&sb, "\\u%04x", r)
		}
	}
	return sb.String(), nil
}

// countOf is "1 torrent", "3 torrents".
func countOf(n int, word string) string {
	return fmt.Sprintf("%d %s%s", n, word, plural(n))
}
