package http

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"github.com/Apollogeddon/distribyted/internal/torrent"
)

const (
	// maxSaves is how many torrents being saved to disk the dashboard lists.
	maxSaves = 4
	// savedShown is how long one that's saved stays on the dashboard.
	savedShown = 24 * time.Hour
	// yieldingNote is why a torrent being saved waits.
	yieldingNote = "Waiting while something plays. It goes on by itself."
)

// saveView is a torrent being saved to disk (torrents/setLocation), or one that is.
type saveView struct {
	ID, Title, Href string
	Level           string // wait, ok or error
	Label           string // "Saving to disk 42%", "Saved to disk", or what's wrong
	Percent         int
	Amount, Place   string
	NoStop          bool // its route saves everything, so it only stops by being removed
	Yielding        bool // it waits for what's played
	at              time.Time
}

func (s saveView) Width() string { return fmt.Sprintf("width: %d%%", s.Percent) }

func (s saveView) Icon() string {
	switch {
	case s.Yielding:
		return "clock"
	case s.Level == "ok":
		return "circle-check"
	case s.Level == "error":
		return "triangle-alert"
	}
	return ""
}

func newSaveView(k torrent.Kept, title, href string) saveView {
	v := saveView{ID: "save-" + k.Hash, Title: title, Href: href, Level: "wait", Place: k.Location, NoStop: k.ByRoute, at: k.Finished}
	if k.Size > 0 {
		v.Percent = int(k.Done * 100 / k.Size)
		v.Amount = humanize.IBytes(uint64(k.Done)) + " of " + humanize.IBytes(uint64(k.Size))
	}
	switch k.State {
	case torrent.KeepDone:
		v.Level, v.Label, v.Percent = "ok", "Saved to disk", 100
		v.Amount = humanize.IBytes(uint64(k.Size))
	case torrent.KeepFailed:
		v.Level, v.Label = "error", k.Problem
	default:
		if k.Paused {
			v.Label = fmt.Sprintf("Paused at %d%%", v.Percent)
			break
		}
		v.Label = fmt.Sprintf("Saving to disk %d%%", v.Percent)
		switch {
		case k.Yielding:
			v.Yielding, v.Label = true, fmt.Sprintf("Waiting at %d%%", v.Percent)
		case k.Waiting && k.Done == 0:
			v.Label = "Waiting to be saved"
		}
	}
	return v
}

// addSaves puts what's being saved to disk in st, what stopped first, and returns what's wrong.
func (d *dashboard) addSaves(st *dashboardStats, now time.Time, titles map[string]libraryName) []problem {
	if d.ss == nil {
		return nil
	}
	var problems []problem
	here := d.ss.GetAllTorrents()
	for hash, k := range keepsOf(d.svc) {
		t := here[hash]
		if t == nil || k.State == torrent.KeepDone && now.Sub(k.Finished) > savedShown {
			continue
		}
		route := d.routeOf(hash)
		tv := torrentView{Name: t.Name(), Library: titles[torrentKey(path.Join("/", route, t.Name()))]}
		st.Saves = append(st.Saves, newSaveView(k, tv.Title(), torrentHref(route, hash)))
	}
	rank := map[string]int{"error": 0, "wait": 1, "ok": 2}
	slices.SortFunc(st.Saves, func(a, b saveView) int {
		if n := rank[a.Level] - rank[b.Level]; n != 0 {
			return n
		}
		if n := b.at.Compare(a.at); n != 0 {
			return n
		}
		if n := b.Percent - a.Percent; n != 0 {
			return n
		}
		return strings.Compare(a.ID, b.ID)
	})
	for _, s := range st.Saves {
		if s.Level == "error" {
			problems = append(problems, problem{text: s.Title + " couldn't be saved to disk", minor: true, href: s.Href, action: "See the torrent"})
		}
	}
	st.Yielding = slices.ContainsFunc(st.Saves, func(s saveView) bool { return s.Yielding })
	if n := len(st.Saves) - maxSaves; n > 0 {
		st.Saves, st.MoreSaves = st.Saves[:maxSaves], n
	}
	return problems
}

var keepRetryHandler = func(s torrentService) gin.HandlerFunc {
	return keepHandler(func(hash string) error { return s.RetryKeep(hash) }, "Saving to disk again.")
}

var keepStopHandler = func(s torrentService) gin.HandlerFunc {
	return keepHandler(func(hash string) error { return s.StopKeep(hash) }, "Stopped saving to disk.")
}

func keepHandler(change func(hash string) error, done string) gin.HandlerFunc {
	return func(c *gin.Context) {
		err := change(strings.ToLower(c.Param("hash")))
		switch {
		case errors.Is(err, torrent.ErrTorrentNotFound):
			c.String(http.StatusNotFound, "That torrent isn't being saved to disk any more.")
			return
		case err != nil:
			log.Error().Err(err).Msg("problem changing how a torrent is saved to disk")
			c.String(http.StatusInternalServerError, "That didn't work: "+err.Error())
			return
		}
		triggerEvents(c, map[string]any{
			"torrent-changed": true,
			"toast":           toast{Level: "success", Message: done},
		})
		c.Status(http.StatusOK)
	}
}
