package http

import (
	"sync"

	"github.com/gin-gonic/gin"
)

// askers are the categories that clients list. Deleting a torrent names only its hash, while the same
// one can be in the categories of several apps, such as two Radarrs, so this tells whose it is.
type askers struct {
	mu sync.Mutex
	by map[string]string // "" for a client that lists several
}

// maxAskers bounds them, as anything can call itself anything.
const maxAskers = 1000

func newAskers() *askers { return &askers{by: map[string]string{}} }

// client is who asks: its session, or without one what else tells it apart.
func (a *askers) client(c *gin.Context) string {
	if sid, err := c.Cookie(sessionCookieName); err == nil && sid != "" {
		return sid
	}
	return clientAddr(c) + " " + c.Request.UserAgent()
}

func (a *askers) asked(c *gin.Context) {
	category, sent := qBitParam(c, "category")
	if !sent || category == "" {
		return
	}
	who := a.client(c)
	a.mu.Lock()
	defer a.mu.Unlock()
	if before, ok := a.by[who]; ok && before != category {
		category = ""
	} else if !ok && len(a.by) >= maxAskers {
		clear(a.by)
	}
	a.by[who] = category
}

// category is the only one the client lists, or "".
func (a *askers) category(c *gin.Context) string {
	who := a.client(c)
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.by[who]
}
