package http

import (
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"github.com/Apollogeddon/distribyted/internal/auth"
	"github.com/Apollogeddon/distribyted/internal/config"
	dlog "github.com/Apollogeddon/distribyted/internal/log"
	"github.com/Apollogeddon/distribyted/internal/torrent"
	"github.com/Apollogeddon/distribyted/web"
)

// readHeaderTimeout bounds how long a client may take to send its request headers, as WebDAV's does.
const readHeaderTimeout = 30 * time.Second

func New(fc *torrent.PieceCache, ss *torrent.Stats, s *torrent.Service, ch *config.Handler, tss []*torrent.Server, fs http.FileSystem, logPath string, conf *config.Root, fusePath string, lfs containerFS, opts ...HandlerOption) error {
	r, err := NewHandler(fc, ss, s, ch, tss, fs, logPath, conf, fusePath, lfs, opts...)
	if err != nil {
		return err
	}

	addr := net.JoinHostPort(conf.HTTPGlobal.IP, strconv.Itoa(conf.HTTPGlobal.Port))
	log.Info().Str(dlog.KeyHost, addr).Msg("starting webserver")

	if err := newServer(addr, r).ListenAndServe(); err != nil {
		return fmt.Errorf("error initializing server: %w", err)
	}

	return nil
}

// newServer serves h on addr. Like WebDAV's, it bounds only the request headers: a download over
// /fs can rightly take hours.
func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
	}
}

func NewHandler(fc *torrent.PieceCache, ss *torrent.Stats, s torrentService, ch *config.Handler, tss []*torrent.Server, fs http.FileSystem, logPath string, conf *config.Root, fusePath string, lfs containerFS, opts ...HandlerOption) (*gin.Engine, error) {
	var o handlerOptions
	for _, opt := range opts {
		opt(&o)
	}

	// without what they were read from, settings can only be shown
	if ch == nil || ch.Now() == nil {
		ch = config.Of(conf)
	}
	se := session{speed: o.speed, ch: ch}
	if se.speed == nil {
		se.speed = torrent.NewSpeed("")
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.RedirectFixedPath = true
	r.RedirectTrailingSlash = true
	r.Use(gin.Recovery())
	// before the request logger, which only applies to the routes added after it
	registerHealth(r, o.ready)
	r.Use(gin.ErrorLogger())
	r.Use(Logger())
	r.Use(crossOriginProtection())
	r.Use(securityHeaders())

	r.GET("/assets/*filepath", func(c *gin.Context) {
		c.FileFromFS(c.Request.URL.Path, http.FS(web.Assets))
	})

	ac := newAuthConfig(conf.HTTPGlobal)
	st := newSessionStore(sessionTTL)
	ll := auth.NewLimiter()
	browserAuth := browserAuthMiddleware(ac, st)
	qbitAuth := qbitAuthMiddleware(ac, st)

	r.GET("/login", loginPageHandler)
	r.HEAD("/login", loginPageHandler) // what a monitor asks for, sent here from /
	r.POST("/login", loginSubmitHandler(ac, st, ll))
	r.POST("/logout", logoutHandler(st))

	if conf.HTTPGlobal.HTTPFS {
		log.Info().Str(dlog.KeyHost, fmt.Sprintf("%s:%d/fs", conf.HTTPGlobal.IP, conf.HTTPGlobal.Port)).Msg("starting HTTPFS")
		h := func(c *gin.Context) {
			p := path.Clean(c.Param("filepath"))
			c.FileFromFS(p, fs)
		}
		fsGroup := r.Group("/fs", browserAuth)
		fsGroup.GET("/*filepath", h)
		fsGroup.HEAD("/*filepath", h)
	}

	if conf.HTTPGlobal.Pprof {
		log.Warn().Msg("pprof debug endpoints enabled at /debug/pprof — diagnostic only, disable when not actively investigating")
		pg := r.Group("/debug/pprof", browserAuth)
		pg.GET("/", gin.WrapF(pprof.Index))
		pg.GET("/cmdline", gin.WrapF(pprof.Cmdline))
		pg.GET("/profile", gin.WrapF(pprof.Profile))
		pg.GET("/symbol", gin.WrapF(pprof.Symbol))
		pg.POST("/symbol", gin.WrapF(pprof.Symbol))
		pg.GET("/trace", gin.WrapF(pprof.Trace))
		pg.GET("/allocs", gin.WrapH(pprof.Handler("allocs")))
		pg.GET("/block", gin.WrapH(pprof.Handler("block")))
		pg.GET("/goroutine", gin.WrapH(pprof.Handler("goroutine")))
		pg.GET("/heap", gin.WrapH(pprof.Handler("heap")))
		pg.GET("/mutex", gin.WrapH(pprof.Handler("mutex")))
		pg.GET("/threadcreate", gin.WrapH(pprof.Handler("threadcreate")))
	}

	pages := r.Group("", browserAuth, withShares(len(tss) > 0))
	{
		dash := &dashboard{conf: conf, fc: fc, ss: ss, svc: s, cfs: lfs, fusePath: fusePath, opts: o, started: time.Now()}
		pages.Any("/", dashboardHandler(dash))
		pages.GET("/dashboard/stats", dashboardStatsHandler(dash))
		pages.GET("/routes", routesHandler(conf, ss, s))
		pages.GET("/routes/table", routesTableHandler(conf, ss, s))
		pages.POST("/routes/torrents", routesAddHandler(conf, ss, s))
		pages.DELETE("/routes/:route/torrents/:hash", routesDeleteHandler(s))
		pages.GET("/routes/:route/torrents/:hash", torrentPageHandler(ss, s, lfs))
		pages.GET("/routes/:route/torrents/:hash/body", torrentBodyHandler(ss, s, lfs))
		pages.POST("/routes/:route/torrents/:hash/prepare", torrentPrepareHandler(ss, lfs))
		pages.POST("/routes/:route/torrents/:hash/peers", findPeersHandler(s))
		pages.POST("/routes/:route/torrents/:hash/keep", keepRetryHandler(s))
		pages.DELETE("/routes/:route/torrents/:hash/keep", keepStopHandler(s))
		pages.GET("/banner", bannerHandler(time.Now(), o.waitingLinks))
		pages.GET("/cache", cachePageHandler(fc, ss, s))
		pages.GET("/cache/list", cacheListHandler(fc, ss, s))
		pages.DELETE("/cache/torrents/:hash", cacheFreeHandler(fc, ss, s))
		su := &setup{session: se, ss: ss, svc: s, conf: conf}
		pages.GET("/setup", su.show)
		pages.POST("/setup", su.save)
		pages.POST("/setup/pause", su.pause)
		pages.POST("/setup/slower", su.slower)
		pages.GET("/logs", logsHandler(logPath))
		pages.GET("/logs/list", logsListHandler(logPath))
		pages.GET("/servers", serversHandler(tss))
		pages.GET("/servers/list", serversListHandler(tss))
		pages.GET("/links", linksPageHandler(s, ss, lfs, o.waitingLinks))
		pages.GET("/links/list", linksListHandler(s, ss, lfs, o.waitingLinks))
		pages.GET("/links/form", linksFormHandler)
		pages.GET("/links/search", linksSearchHandler(lfs))
		pages.POST("/links", linksAddHandler(lfs))
		pages.DELETE("/links/entry", linksDeleteHandler(lfs, s))
		pages.GET("/files", filesPageHandler(lfs, conf))
		pages.GET("/files/list", filesListHandler(lfs, conf))
		pages.GET("/files/folder", filesFolderFormHandler)
		pages.POST("/files/folder", filesFolderHandler(lfs))
		pages.GET("/files/rename", filesRenameFormHandler)
		pages.POST("/files/rename", filesRenameHandler(lfs))
		pages.DELETE("/files/entry", filesDeleteHandler(lfs))
		pages.GET("/files/readiness", filesReadinessHandler(lfs, ch))
		pages.POST("/files/prepare", filesPrepareHandler(lfs, ch))
		pages.GET("/version/api", qBitWebapiVersionHandler)
	}

	api := r.Group("/api", browserAuth)
	{
		api.GET("/log", apiLogHandler(logPath))
		api.GET("/status", apiStatusHandler(fc, ss))
		api.GET("/servers", apiServersHandler(tss))

		api.GET("/routes", apiRoutesHandler(ss))
		api.POST("/routes/:route/torrent", apiAddTorrentHandler(s))
		api.DELETE("/routes/:route/torrent/:torrent_hash", apiDelTorrentHandler(s))

		api.GET("/links", apiListLinksHandler(s, ss))
		api.POST("/links", apiAddLinkHandler(lfs))
		api.DELETE("/links/*path", apiDelLinkHandler(lfs, s))

		api.GET("/fs/*path", apiFsListHandler(lfs))
		api.DELETE("/fs/*path", apiFsDeleteHandler(lfs))
		api.POST("/fs/mkdir", apiFsMkdirHandler(lfs))
		api.POST("/fs/rename", apiFsRenameHandler(lfs))
	}

	cs := newCategoryStore()
	who := newAskers()

	qbitPublic := r.Group("/api/v2")
	{
		qbitPublic.Any("/auth/login", qBitLoginHandler(ac, st, ll))
		// endpoints that change state accept POST only, as in qBittorrent itself, so the
		// cross-origin check below covers them
		qbitPublic.POST("/auth/logout", qBitLogoutHandler(st))
	}

	qbit := r.Group("/api/v2", qbitAuth)
	{
		qbit.Any("/app/webapiVersion", qBitWebapiVersionHandler)
		qbit.Any("/app/version", qBitAppVersionHandler)
		qbit.Any("/app/preferences", qBitAppPreferencesHandler(conf, se, fusePath))
		qbit.POST("/app/setPreferences", se.setPreferences)
		qbit.Any("/transfer/info", qBitTransferInfoHandler(ss, se))
		qbit.Any("/transfer/speedLimitsMode", se.speedLimitsMode)
		qbit.POST("/transfer/setSpeedLimitsMode", se.setSpeedLimitsMode)
		qbit.POST("/transfer/toggleSpeedLimitsMode", se.toggleSpeedLimitsMode)
		qbit.Any("/transfer/downloadLimit", limit(se, func(r torrent.Rates) int64 { return r.Down }))
		qbit.Any("/transfer/uploadLimit", limit(se, func(r torrent.Rates) int64 { return r.Up }))
		qbit.POST("/transfer/setDownloadLimit", setLimit(se, "dl_limit"))
		qbit.POST("/transfer/setUploadLimit", setLimit(se, "up_limit"))
		qbit.Any("/torrents/info", qBitTorrentsInfoHandler(ss, s, who, fusePath))
		qbit.Any("/torrents/properties", qBitTorrentsPropertiesHandler(ss, s, conf, fusePath))
		qbit.Any("/torrents/files", qBitTorrentsFilesHandler(s))
		qbit.POST("/torrents/filePrio", qBitTorrentsFilePrioHandler(s))
		qbit.Any("/torrents/categories", qBitTorrentsCategoriesHandler(cs, conf.Routes, ss, fusePath))
		qbit.POST("/torrents/createCategory", qBitTorrentsCreateCategoryHandler(cs))
		qbit.POST("/torrents/removeCategories", qBitTorrentsRemoveCategoriesHandler(cs))
		qbit.POST("/torrents/setCategory", qBitTorrentsMockHandler)
		qbit.POST("/torrents/addTags", qBitTorrentsMockHandler)
		// qBittorrent 5 calls them stop and start
		for _, name := range []string{"pause", "stop"} {
			qbit.POST("/torrents/"+name, qBitTorrentsPauseHandler(s, true))
		}
		for _, name := range []string{"resume", "start"} {
			qbit.POST("/torrents/"+name, qBitTorrentsPauseHandler(s, false))
		}
		qbit.Any("/sync/maindata", qBitSyncMaindataHandler(ss, s, se, cs, conf.Routes, fusePath))
		qbit.POST("/torrents/add", qBitTorrentsAddHandler(s))
		qbit.POST("/torrents/setLocation", qBitTorrentsSetLocationHandler(s, who, fusePath))
		qbit.POST("/torrents/delete", qBitTorrentsDeleteHandler(s, who))
	}

	r.NoRoute(notFoundHandler(ac, st))

	return r, nil
}

// notFoundHandler shows a signed-in browser the way back from an address no page has. Everyone
// else keeps the plain 404: signed out it would say more than before, and an API client, an
// asset or a part of a page htmx asks for has no use for a page.
func notFoundHandler(ac authConfig, st *sessionStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		p := c.Request.URL.Path
		switch {
		case c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead,
			p == "/api" || strings.HasPrefix(p, "/api/"),
			strings.HasPrefix(p, "/assets/"), strings.HasPrefix(p, "/debug/"),
			c.GetHeader("HX-Request") == "true",
			!strings.Contains(c.GetHeader("Accept"), "text/html"),
			!sessionValid(c, ac, st):
			return // gin answers with its own
		}
		render(c, http.StatusNotFound, notFoundView())
	}
}

func Logger() gin.HandlerFunc {
	l := dlog.Logger("http")
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		raw := c.Request.URL.RawQuery
		c.Next()
		if raw != "" {
			path = path + "?" + raw
		}
		msg := c.Errors.String()
		if msg == "" {
			msg = "Request"
		}

		s := c.Writer.Status()
		switch {
		case s >= 400 && s < 500:
			l.Warn().Str(dlog.KeyPath, path).Int("status", s).Msg(msg)
		case s >= 500:
			l.Error().Str(dlog.KeyPath, path).Int("status", s).Msg(msg)
		default:
			l.Debug().Str(dlog.KeyPath, path).Int("status", s).Msg(msg)
		}
	}
}

// crossOriginProtection rejects state-changing requests a browser sends from another
// origin, using Sec-Fetch-Site or Origin. Other sites on the same host count as other
// origins, which SameSite=Lax cookies alone don't stop. Clients that send neither header,
// such as Sonarr, Radarr and curl, are not browsers and pass.
func crossOriginProtection() gin.HandlerFunc {
	cop := http.NewCrossOriginProtection()
	return func(c *gin.Context) {
		if err := cop.Check(c.Request); err != nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-origin request rejected"})
			return
		}
		c.Next()
	}
}
