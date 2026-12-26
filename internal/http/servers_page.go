package http

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/gin-gonic/gin"

	"github.com/Apollogeddon/distribyted/internal/torrent"
)

// The Shared folders page shows each folder distribyted shares as a torrent: its state, its
// magnet link to copy, and who is connected. The folder itself is set in the configuration
// file, so it is shown, not edited.

type serversPage struct {
	Title   string
	Servers []serverView
}

type serverView struct {
	torrent.ServerInfo
	Level                string // ok, wait, warn or error
	Updated, UpdatedFull string
}

var serverLevels = map[string]string{"Seeding": "ok", "Reading": "wait", "Updating": "wait", "Error": "error"}

// countPeople is how many are connected to a shared folder, and how many have all of it.
func countPeople(peers, seeds int) string {
	if peers == 0 {
		return "Nobody"
	}
	out := people(peers)
	out = strings.ToUpper(out[:1]) + out[1:]
	if seeds > 0 {
		out += fmt.Sprintf(", %d with all of it", seeds)
	}
	return out
}

func newServersPage(tss []*torrent.Server) serversPage {
	page := serversPage{Title: "Servers"}
	for _, s := range tss {
		info := s.Info()
		v := serverView{ServerInfo: info, Level: serverLevels[info.State]}
		if v.Level == "" {
			v.Level = "warn"
		}
		if info.UpdatedAt > 0 {
			t := time.Unix(info.UpdatedAt, 0)
			v.Updated = humanize.Time(t)
			v.UpdatedFull = t.Format(time.RFC1123)
		}
		page.Servers = append(page.Servers, v)
	}
	return page
}

var serversHandler = func(tss []*torrent.Server) gin.HandlerFunc {
	return func(c *gin.Context) {
		render(c, http.StatusOK, serversView(newServersPage(tss)))
	}
}

var serversListHandler = func(tss []*torrent.Server) gin.HandlerFunc {
	return func(c *gin.Context) {
		render(c, http.StatusOK, serversList(newServersPage(tss)))
	}
}
