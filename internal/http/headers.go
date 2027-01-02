package http

import (
	"strings"

	"github.com/gin-gonic/gin"
)

const (
	// pagePolicy lets the pages use their own files only, and no other site show them. Meters set
	// their width in a style attribute.
	pagePolicy = "default-src 'none'; script-src 'self'; style-src 'self'; style-src-attr 'unsafe-inline'; " +
		"img-src 'self' data:; font-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
	// filePolicy is for what is in a torrent, which can be a web page: in a sandbox it runs no
	// scripts, so it can't act as whoever is signed in. Browsers need allow-same-origin to play a video.
	filePolicy = "sandbox allow-same-origin; default-src 'none'; img-src 'self' data:; media-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'"
)

// securityHeaders tells browsers what the answers may do.
func securityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.Writer.Header()
		h.Set("Content-Security-Policy", pagePolicy)
		if strings.HasPrefix(c.Request.URL.Path, "/fs/") {
			h.Set("Content-Security-Policy", filePolicy)
		}
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		c.Next()
	}
}
