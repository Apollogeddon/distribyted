package http

import (
	"cmp"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/gin-gonic/gin"

	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/Apollogeddon/distribyted/internal/torrent"
)

// The Cache page shows what the piece cache (global_cache_size) holds, torrent by torrent,
// and frees one torrent's share, so a film that played yesterday and buffers today can be
// explained: its pieces were read longest ago, and evicted.

type cachePage struct {
	Title          string
	Used, Capacity string
	Percent        int
	HasCache       bool
	// Tiles are how soon files start, and how much is kept for that.
	Tiles     []tile
	Torrents  []cachedView
	Other     string // pieces of torrents no longer loaded, or ""
	Downloads downloadsView
}

// tile is a figure in a box, and what it's of.
type tile struct{ Name, Value, Note string }

// downloadsView is what was downloaded, by why.
type downloadsView struct {
	Since string
	Rows  []downloadRow
	// Day and Total are every reason's together
	Day, Total string
}

type downloadRow struct {
	Reason, Day, Total string
	// Note is what the reason means, where that isn't plain, or ""
	Note string
	// Again is how much of the last day's was downloaded before, and evicted, or ""
	Again string
}

type cachedView struct {
	ID, Href     string
	Name         string // the library's title for the torrent, or its release name
	Release      string // the release name, when Name is the library's
	Size         string
	Pieces       string
	Percent      int // of the cache's capacity
	LastRead     string
	FreeURL      string
	FreeQuestion string
}

func (v cachedView) Width() string { return fmt.Sprintf("width: %d%%", max(v.Percent, 1)) }

func (p cachePage) Width() string { return fmt.Sprintf("width: %d%%", p.Percent) }

// newCachePage lists the cache by torrent, under the names the library has for them
// (torrentTitles).
func newCachePage(fc *torrent.PieceCache, ss *torrent.Stats, titles map[string]libraryName, now time.Time) cachePage {
	page := cachePage{Title: "Cache", Downloads: newDownloadsView(dfs.Fetched(), now), Tiles: firstByteTiles(dfs.FirstBytes())}
	if fc == nil {
		return page
	}
	info := fc.Info()
	page.HasCache = info.Capacity > 0
	page.Used = humanize.IBytes(uint64(max(info.Filled, 0)))
	page.Capacity = humanize.IBytes(uint64(max(info.Capacity, 0)))
	if info.Capacity > 0 {
		page.Percent = int(min(info.Filled*100/info.Capacity, 100))
	}

	if pi, ok := fc.ProtectedInfo(); ok {
		page.Tiles = append(page.Tiles, tile{"Kept for quick starts", humanize.IBytes(uint64(max(pi.Filled, 0))), "of " + humanize.IBytes(uint64(max(pi.Capacity, 0)))})
	}

	var u torrent.CacheUsage
	if ss != nil {
		u = torrent.GetCacheUsage(fc, ss.GetAllTorrents())
	} else {
		u = torrent.GetCacheUsage(fc, nil)
	}
	for _, c := range u.Torrents {
		v := cachedView{
			ID:      "cached-" + c.Hash,
			Name:    c.Name,
			Size:    humanize.IBytes(uint64(c.Bytes)),
			Pieces:  countOf(c.Pieces, "piece"),
			FreeURL: "/cache/torrents/" + c.Hash,
		}
		if info.Capacity > 0 {
			v.Percent = int(min(c.Bytes*100/info.Capacity, 100))
		}
		if !c.LastRead.IsZero() {
			v.LastRead = "read " + humanize.RelTime(c.LastRead, now, "ago", "from now")
		}
		if ss != nil {
			if r := ss.GetRouteFromHash(c.Hash); r != "" {
				v.Href = torrentHref(r, c.Hash)
				if title := titles[torrentKey(path.Join("/", r, c.Name))].Title; title != "" {
					v.Name, v.Release = title, c.Name
				}
			}
		}
		v.FreeQuestion = "Free the " + v.Size + " “" + v.Name + "” has in the cache? Its pieces download again when it's next played."
		page.Torrents = append(page.Torrents, v)
	}
	if u.OtherPieces > 0 {
		page.Other = humanize.IBytes(uint64(u.OtherBytes)) + " in " + countOf(u.OtherPieces, "piece") +
			" of torrents no longer loaded, which go first as space is needed."
	}
	return page
}

func newDownloadsView(f dfs.FetchStats, now time.Time) downloadsView {
	v := downloadsView{Since: humanize.RelTime(f.Since, now, "ago", "from now")}
	var day, total int64
	for _, c := range f.Reasons {
		row := downloadRow{Reason: c.Reason.String(), Day: humanize.IBytes(uint64(c.Day)), Total: humanize.IBytes(uint64(c.Total))}
		if c.Reason == dfs.ReasonRead {
			row.Note = "By a player or another app"
		}
		if c.DayAgain > 0 {
			row.Again = humanize.IBytes(uint64(c.DayAgain)) + " of it again, after it was evicted"
		}
		day, total = day+c.Day, total+c.Total
		v.Rows = append(v.Rows, row)
	}
	v.Day, v.Total = humanize.IBytes(uint64(day)), humanize.IBytes(uint64(total))
	return v
}

// firstByteTiles is how long the latest opens waited for their first byte.
func firstByteTiles(s dfs.FirstByteStats) []tile {
	switch s.Count {
	case 0:
		return nil
	case 1:
		return []tile{{"Latest start", roundDuration(s.Median), "to the first byte"}}
	}
	return []tile{
		{"Usual start", roundDuration(s.Median), "to the first byte"},
		{"Slow start", roundDuration(s.P95), "1 in 20 takes longer"},
	}
}

func roundDuration(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(100 * time.Millisecond).String()
}

var cachePageHandler = func(fc *torrent.PieceCache, ss *torrent.Stats, s torrentService) gin.HandlerFunc {
	return func(c *gin.Context) {
		render(c, http.StatusOK, cacheView(newCachePage(fc, ss, torrentTitles(s), time.Now())))
	}
}

var cacheListHandler = func(fc *torrent.PieceCache, ss *torrent.Stats, s torrentService) gin.HandlerFunc {
	return func(c *gin.Context) {
		render(c, http.StatusOK, cacheList(newCachePage(fc, ss, torrentTitles(s), time.Now())))
	}
}

var cacheFreeHandler = func(fc *torrent.PieceCache, ss *torrent.Stats, s torrentService) gin.HandlerFunc {
	return func(c *gin.Context) {
		hash := strings.ToLower(c.Param("hash"))
		var t dfs.Torrent
		if ss != nil {
			t = ss.GetAllTorrents()[hash]
		}
		if t == nil {
			c.String(http.StatusNotFound, "That torrent isn't loaded any more.")
			return
		}
		n := torrent.EvictFromCache(fc, t)
		name := cmp.Or(torrentTitles(s)[torrentKey(path.Join("/", ss.GetRouteFromHash(hash), t.Name()))].Title, t.Name())
		triggerEvents(c, map[string]any{
			"cache-changed": true,
			"toast":         toast{Level: "success", Message: "Freed " + countOf(n, "piece") + " of “" + name + "”."},
		})
		c.Status(http.StatusOK)
	}
}
