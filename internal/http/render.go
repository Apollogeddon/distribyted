package http

import (
	"context"

	"github.com/a-h/templ"
	"github.com/gin-gonic/gin"
)

// render writes a page or fragment with the given status. Headers set before it, such as
// HX-Trigger, go out with it.
func render(c *gin.Context, status int, comp templ.Component) {
	c.Header("Content-Type", "text/html; charset=utf-8")
	c.Status(status)
	if err := comp.Render(c.Request.Context(), c.Writer); err != nil {
		_ = c.Error(err)
	}
}

// sharesFolders marks a request while folders are shared, for the links between the library's pages.
type sharesFolders struct{}

func withShares(shared bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if shared {
			c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), sharesFolders{}, true))
		}
	}
}
