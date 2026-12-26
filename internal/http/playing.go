package http

import (
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/dustin/go-humanize"

	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/Apollogeddon/distribyted/internal/torrent"
)

// The dashboard's Now playing list is the files being read now: what a player is streaming,
// how far in it is, how much is cached ahead, and whether it's about to wait for data.

const (
	// waitWarning is how long a read may wait for data before it's shown as stuck.
	waitWarning = 2 * time.Second
	// pausedAfter is how long without a read before a file shows as paused, its player
	// having buffered enough.
	pausedAfter = 5 * time.Second
	// lowAhead is cached data ahead of play that's too little to ride out a lost swarm.
	lowAhead = 16 << 20
	// wellAhead is enough playing time cached ahead to call a stream well ahead.
	wellAhead = time.Minute

	waitingLabel = "Waiting for data"
	noPeersLabel = "May stop"
)

type playingView struct {
	ID string
	// Title is the name the library knows the file by, such as "Dune Part Two (2024)", or the
	// file's own name when nothing links to it; Source is its torrent's name.
	Title, Source string
	Status        health
	// Played and Buffered are how far into the file play and the cached data ahead of it
	// reach, in percent.
	Played, Buffered int
	Cached           []bool
	// WellAhead is set when at least a minute more, or all the rest, is cached.
	WellAhead bool
	// Position, Buffer and Transfer say where it is: "1:02:10 of 2:46:00", "The next 56 seconds
	// are ready.", "Reading 9.0 MiB/s, with 34 people sharing it."
	Position, Buffer, Transfer string
	TorrentHref                string
}

func (v playingView) PlayedWidth() string   { return fmt.Sprintf("width: %d%%", v.Played) }
func (v playingView) BufferedWidth() string { return fmt.Sprintf("width: %d%%", v.Buffered) }
func (v playingView) HeadLeft() string      { return fmt.Sprintf("left: %d%%", v.Played) }

// activeReads is what's being read now; a var so tests can stand in for the filesystem.
var activeReads = dfs.ActiveReads

// libraryNames maps each linked file to the path the library knows it by.
func libraryNames(s torrentService) map[string]string {
	out := map[string]string{}
	if s == nil {
		return out
	}
	links, err := s.ListLinks()
	if err != nil {
		return out
	}
	for newpath, src := range links {
		if !torrent.IsLinkSource(src) {
			continue
		}
		np := normalizeLinkPath(newpath)
		// a film linked twice keeps one name, the same each refresh
		if cur, ok := out[src]; !ok || np < cur {
			out[src] = np
		}
	}
	return out
}

func newPlayingViews(ss *torrent.Stats, s torrentService, now time.Time) []playingView {
	reads := activeReads()
	if len(reads) == 0 {
		return nil
	}
	names := libraryNames(s)
	var out []playingView
	for _, r := range reads {
		v := playingView{
			// not its place in the list, which changes as they're read
			ID:    "playing-" + r.Hash + "-" + url.QueryEscape(r.Path),
			Title: path.Base(r.Path),
		}
		if ss != nil {
			v.Source = ss.Name(r.Hash)
			if route := ss.GetRouteFromHash(r.Hash); route != "" {
				v.TorrentHref = torrentHref(route, r.Hash)
				if np, ok := names[path.Join("/", route, r.Path)]; ok {
					v.Title = strings.TrimSuffix(path.Base(np), path.Ext(np))
				}
			}
		}
		if r.Size > 0 {
			v.Played = int(min(r.Pos*100/r.Size, 100))
			v.Buffered = int(min((r.Pos+r.Ahead)*100/r.Size, 100))
		}
		v.Cached = r.Cached
		v.Position, v.Buffer, v.Transfer = playingFacts(r)
		v.Status = playingStatus(r, now)
		v.WellAhead = restCached(r) || playTime(r, r.Ahead) >= wellAhead
		out = append(out, v)
	}
	return out
}

// restCached reports whether everything from here to the end is cached.
func restCached(r dfs.ReadActivity) bool { return r.Size > 0 && r.Pos+r.Ahead >= r.Size }

// playTime is how long n bytes of the file play for, or 0 when it isn't known.
func playTime(r dfs.ReadActivity, n int64) time.Duration {
	if r.Duration <= 0 || r.Size <= 0 {
		return 0
	}
	return time.Duration(float64(r.Duration) * float64(n) / float64(r.Size))
}

// playingFacts says where play is, how much is ready ahead of it, and what's coming in: in time
// for a video or audio file whose duration is known, in bytes for anything else.
func playingFacts(r dfs.ReadActivity) (position, buffer, transfer string) {
	bytesOf := func(n int64) string { return humanize.IBytes(uint64(max(n, 0))) }
	if r.Duration > 0 && r.Size > 0 {
		position = clock(playTime(r, r.Pos)) + " of " + clock(r.Duration)
	} else {
		position = bytesOf(r.Pos) + " of " + bytesOf(r.Size)
	}

	ahead := playTime(r, r.Ahead)
	switch {
	case restCached(r):
		buffer = "All the rest is ready."
	case r.Ahead <= 0 || r.Duration > 0 && ahead < 2*time.Second:
		buffer = "Nothing is ready ahead."
	case r.Duration > 0:
		buffer = "The next " + span(ahead) + " are ready."
	default:
		buffer = "The next " + bytesOf(r.Ahead) + " is ready."
	}

	switch {
	case r.Rate > 0 && r.Peers > 0:
		transfer = "Reading " + rate(r.Rate, 1) + ", with " + people(r.Peers) + " sharing it."
	case r.Peers == 0:
		transfer = "Nobody is sharing it now."
	default:
		transfer = strings.ToUpper(people(r.Peers)[:1]) + people(r.Peers)[1:] + " sharing it."
	}
	return position, buffer, transfer
}

// people counts the peers of a torrent.
func people(n int) string {
	if n == 1 {
		return "one person"
	}
	return fmt.Sprintf("%d people", n)
}

// clock is d as a player shows it: 1:02:10, or 14:30 under an hour.
func clock(d time.Duration) string {
	s := int(d.Round(time.Second) / time.Second)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// span is a length of time in words: 56 seconds, 3 minutes, 1 hour 20 minutes.
func span(d time.Duration) string {
	s := int(d.Round(time.Second) / time.Second)
	switch {
	case s < 90:
		return countOf(s, "second")
	case s < 3570:
		return countOf((s+30)/60, "minute")
	}
	m := (s + 30) / 60
	if m%60 == 0 {
		return countOf(m/60, "hour")
	}
	return countOf(m/60, "hour") + " " + countOf(m%60, "minute")
}

// playingStatus is how a stream is doing and, when that isn't well, why.
func playingStatus(r dfs.ReadActivity, now time.Time) health {
	switch {
	case r.Waiting >= waitWarning:
		reason := "It has waited " + span(r.Waiting) + ". "
		switch r.Peers {
		case 0:
			reason += "Nobody is sharing it now, so no more can download."
		case 1:
			reason += "Only one person is sharing it."
		default:
			reason += fmt.Sprintf("%d people are sharing it, but this part hasn't come yet.", r.Peers)
		}
		return health{Level: "warn", Label: waitingLabel, Reason: reason}
	case r.Peers == 0 && !restCached(r) && r.Ahead < lowAhead:
		return health{Level: "warn", Label: noPeersLabel, Reason: "Nobody is sharing it now, so it will stop once what's ready runs out."}
	case now.Sub(r.LastRead) >= pausedAfter:
		return health{Level: "wait", Label: "Paused"}
	case r.Peers == 1 && !restCached(r):
		return health{Level: "ok", Label: "Playing", Reason: "Only one person is sharing it, so it may pause."}
	}
	return health{Level: "ok", Label: "Playing"}
}
