package http

import (
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Apollogeddon/distribyted/internal/torrent"
)

// The library is three pages under one name: the torrents (/routes), the files the mounts show
// and the links into them. A torrent goes by the name its links give it, where it has any, as a
// release's own name is hard to read.

const (
	// maxStuck is how many torrents nobody shares are listed first. The rest are a sort away.
	maxStuck = 3
	// metadataPatience is how long a torrent may look for its file list before it counts as stuck.
	metadataPatience = 5 * time.Minute
)

// libraryName is what the links to a torrent's files say about it.
type libraryName struct {
	Title string // empty when they don't agree on one
	Files int    // how many of its files are linked
}

// seasonFolder is a folder inside a title's, which doesn't name it: a season, a disc, or the
// subtitles and extras kept beside a film.
var seasonFolder = regexp.MustCompile(`(?i)^((season|series|disc|disk|cd)[\s._-]*\d*|specials?|subs|subtitles|extras|featurettes)$`)

// titleOf is the title a library path files something under: the folder named after it, or the
// file's own name when it's straight in a library's folder.
func titleOf(p string) string {
	parts := strings.Split(strings.Trim(path.Clean("/"+p), "/"), "/")
	file := parts[len(parts)-1]
	dirs := parts[:len(parts)-1]
	for len(dirs) > 1 && seasonFolder.MatchString(dirs[len(dirs)-1]) {
		dirs = dirs[:len(dirs)-1]
	}
	if len(dirs) > 1 {
		return dirs[len(dirs)-1]
	}
	return strings.TrimSuffix(file, path.Ext(file))
}

// torrentKey is where a torrent's files start: its route, and its folder or only file.
func torrentKey(p string) string {
	parts := strings.SplitN(strings.TrimPrefix(p, "/"), "/", 3)
	return strings.Join(parts[:min(len(parts), 2)], "/")
}

// torrentTitles maps each linked torrent's torrentKey to its name in the library.
func torrentTitles(s torrentService) map[string]libraryName {
	out := map[string]libraryName{}
	for src, np := range libraryNames(s) {
		key, title := torrentKey(src), titleOf(np)
		n, seen := out[key]
		if seen && n.Title != title {
			title = ""
		}
		out[key] = libraryName{Title: title, Files: n.Files + 1}
	}
	return out
}

// stuck reports whether a torrent can't play what isn't cached, as nobody connected has it.
func stuck(ts *torrent.TorrentStats) bool {
	patience := seederGrace
	if ts.TotalPieces == 0 && ts.PieceSize == 0 {
		patience = metadataPatience
	}
	return ts.Peers == 0 && time.Duration(ts.AgeSeconds*float64(time.Second)) >= patience
}

// findPeersHandler looks for a torrent's peers now rather than at its next announce.
var findPeersHandler = func(s torrentService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if s == nil {
			c.String(http.StatusServiceUnavailable, "Torrents aren't running.")
			return
		}
		if err := s.FindPeers(strings.ToLower(c.Param("hash"))); err != nil {
			c.String(http.StatusNotFound, "That torrent isn't here any more.")
			return
		}
		triggerEvents(c, map[string]any{
			"toast": toast{Level: "success", Message: "Looking for peers. It can take a minute."},
		})
		c.Status(http.StatusOK)
	}
}
