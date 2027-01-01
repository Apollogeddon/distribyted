package http

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/Apollogeddon/distribyted/internal/torrent"
)

// HandlerOption configures NewHandler.
type HandlerOption func(*handlerOptions)

type handlerOptions struct {
	ready func() bool
	// waitingLinks lists the links still waiting for their torrents after a start
	waitingLinks func() []string
	// mounted reports whether the FUSE mount is up, or is nil without one
	mounted func() bool
	loading func() torrent.LoadProgress
	speed   *torrent.Speed
}

// WithSpeed sets what the speed limits are changed and read through.
func WithSpeed(s *torrent.Speed) HandlerOption {
	return func(o *handlerOptions) { o.speed = s }
}

// WithMount sets where the dashboard learns whether the FUSE mount is up. Leave it out when
// there isn't one.
func WithMount(mounted func() bool) HandlerOption {
	return func(o *handlerOptions) {
		o.mounted = mounted
	}
}

// WithLoading sets where the dashboard learns how the torrents added at a start are doing.
func WithLoading(loading func() torrent.LoadProgress) HandlerOption {
	return func(o *handlerOptions) {
		o.loading = loading
	}
}

// WithWaitingLinks sets where the Links page learns which links are still waiting for their
// torrents to load.
func WithWaitingLinks(waiting func() []string) HandlerOption {
	return func(o *handlerOptions) {
		o.waitingLinks = waiting
	}
}

// WithReadiness sets what /readyz reports. Without it the handler is ready as soon as it serves,
// as it is built only after the torrent client has started and the routes have loaded.
func WithReadiness(ready func() bool) HandlerOption {
	return func(o *handlerOptions) {
		o.ready = ready
	}
}

// registerHealth adds /healthz and /readyz. They answer without authentication, so they say
// nothing but the status, and they aren't logged, as probes call them every few seconds.
func registerHealth(r *gin.Engine, ready func() bool) {
	healthz := func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	}
	readyz := func(c *gin.Context) {
		if ready != nil && !ready() {
			c.String(http.StatusServiceUnavailable, "not ready")
			return
		}
		c.String(http.StatusOK, "ok")
	}
	r.GET("/healthz", healthz)
	r.HEAD("/healthz", healthz)
	r.GET("/readyz", readyz)
	r.HEAD("/readyz", readyz)
}
