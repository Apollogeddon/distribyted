package testenv

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Apollogeddon/distribyted/internal/config"
	"github.com/Apollogeddon/distribyted/internal/fs"
	dhttp "github.com/Apollogeddon/distribyted/internal/http"
	"github.com/Apollogeddon/distribyted/internal/testport"
	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
	"github.com/Apollogeddon/distribyted/internal/torrent/loader"
	"github.com/Apollogeddon/distribyted/internal/webdav"
	"github.com/anacrolix/dht/v2"
	"github.com/anacrolix/dht/v2/bep44"
	"github.com/anacrolix/missinggo/v2/filecache"
	atorrent "github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/storage"
	"github.com/rs/zerolog/log"
	"gopkg.in/yaml.v3"
)

// noopBEP44Store is a bep44.Store that does nothing.
// DHT is disabled in testenv apps, or on with no nodes to ask, so the store is never called.
// Using a no-op avoids opening a badger DB whose internal goroutines
// (updateSize) can deadlock SignalAndWait under -race.
type noopBEP44Store struct{}

func (noopBEP44Store) Put(*bep44.Item) error                 { return nil }
func (noopBEP44Store) Get(bep44.Target) (*bep44.Item, error) { return nil, bep44.ErrItemNotFound }
func (noopBEP44Store) Del(bep44.Target) error                { return nil }

type TestApp struct {
	Config  *config.Root
	Client  *atorrent.Client
	Service *dtorrent.Service
	Stats   *dtorrent.Stats
	Timings *dtorrent.Timings
	FS      *fs.ContainerFs
	TempDir string
	Cache   *filecache.Cache
	// Pieces is Cache as the app uses it, with the protected cache when there is one
	Pieces       *dtorrent.PieceCache
	LimitStorage *limitStorage
	HTTPAddr     string
	WebDavAddr   string
	httpServer   *http.Server
	db           *loader.DB
	pc           storage.PieceCompletion
	KeepTempDir  bool
	ctx          context.Context
	cancel       context.CancelFunc
	linkRetryWg  sync.WaitGroup
	Restorer     *dtorrent.LinkRestorer
	httpClient   *http.Client
}

func NewTestApp() (*TestApp, error) {
	return newTestApp("", nil, true, false, false, false, nil)
}

func NewTestAppLimited(limit int64) (*TestApp, error) {
	tempDir, err := os.MkdirTemp("", "distribyted-test-limited")
	if err != nil {
		return nil, err
	}
	return newTestApp(tempDir, &limit, false, false, false, false, nil)
}

func NewTestAppWithDir(tempDir string) (*TestApp, error) {
	return newTestApp(tempDir, nil, false, false, false, false, nil)
}

// NewTestAppNoDefaultDialer is like NewTestApp, but disables TCP so the
// client never registers its listen socket as a default dialer (see
// anacrolix/torrent's Client.dialers / DialForPeerConns). Without this, a
// custom Dialer added via Client.AddDialer (e.g. ThrottledDialer) still
// loses every connection race to the fast, unthrottled default dialer,
// making the addition a no-op. A manually-added dialer still connects fine
// over TCP regardless of this flag — it isn't gated the same way.
func NewTestAppNoDefaultDialer() (*TestApp, error) {
	return newTestApp("", nil, true, true, false, false, nil)
}

// NewTestAppNoDefaultDialerResponsive is NewTestAppNoDefaultDialer with
// config.TorrentGlobal.ResponsiveReads on, for benchmarks comparing
// responsive vs. default read latency under the same throttled-dialer
// conditions (see internal/fs/torrent.go's responsive field).
func NewTestAppNoDefaultDialerResponsive() (*TestApp, error) {
	return newTestApp("", nil, true, true, false, true, nil)
}

// NewTestAppThrottledWebseed is NewTestAppNoDefaultDialer with the same
// latency/bandwidth model also applied to the webseed HTTP client
// (ClientConfig.HTTPDialContext), so a benchmark comparing webseed vs. peer
// cold-start time throttles both paths identically instead of running
// webseed traffic over unthrottled loopback HTTP. See
// ThrottledDialer.HTTPDialContext's doc comment for why this can't just be
// added after construction the way the peer dialer can (app.Client.AddDialer
// still needs to be called separately for the peer side — this only wires
// the webseed side).
func NewTestAppThrottledWebseed(latency time.Duration, bytesPerSecond int) (*TestApp, error) {
	throttle := ThrottledDialer{Latency: latency, BytesPerSecond: bytesPerSecond}
	return newTestApp("", nil, true, true, false, false, throttle.HTTPDialContext)
}

// NewTestAppProductionStorage is like NewTestApp, but backs torrent data
// with storage.NewResourcePiecesOpts(filecache, ...) instead of the
// in-memory or FileWithCompletion backends the other constructors use.
// This is what cmd/distribyted/main.go actually uses in production
// (FileWithCompletion is only a Windows fallback), and its incomplete-piece
// read path (a directory scan plus one file open per 16KiB chunk) has a
// real cost that MapClientImpl/FileWithCompletion don't — needed to measure
// changes like responsive reads whose production impact can otherwise look
// free in a benchmark.
//
// KNOWN INTERMITTENTLY UNRELIABLE as of this writing: a manual end-to-end
// check against a loopback seeder failed piece hash verification ("piece
// failed hash. banning peer") on this storage backend once, with a
// Capacity func set, under heavy concurrent system load (many other
// go test processes running at once) and without -race. Follow-up: ~40
// repro attempts across single-chunk pieces, multi-chunk pieces, the exact
// original scenario, with and without -race, and under deliberately
// induced CPU contention (20x `yes` competing for the CPU) all passed
// cleanly — so this is not a simple, reliably-reproducible bug in this
// constructor's own wiring (bare storage.NewResourcePieces() with no
// Capacity func failed identically when first isolated, ruling out the
// Capacity func as the cause). Left as an open, load-dependent heisenbug;
// suspect a narrow read-during-write timing window in the underlying
// library's piecePerResource (upstream, not this repo) that only heavy
// scheduler contention widens enough to hit. Do not treat a failure here as
// a regression in whatever you're actually testing, but also don't assume
// it can't recur — it did, once, under load resembling a busy CI machine.
func NewTestAppProductionStorage() (*TestApp, error) {
	return newTestApp("", nil, false, false, true, false, nil)
}

// testAppOption changes a test app's torrent settings, or its torrent client before the
// app loads its saved torrents.
type testAppOption struct {
	torrent func(*config.TorrentGlobal)
	client  func(*atorrent.Client)
	// clientConfig changes what the torrent client is built from
	clientConfig func(*atorrent.ClientConfig)
	// cacheCapacity, if not 0, limits the production storage's piece cache to this many bytes,
	// with the capacity told to the client and the reads guarded, as cmd/distribyted does
	cacheCapacity int64
	// protectPercent, with cacheCapacity, keeps that share of it for files' start pieces
	// (protected_cache_percent)
	protectPercent int64
	// keep lets torrents be saved to disk (torrents/setLocation)
	keep *dtorrent.KeepOptions
}

// NewTestAppKeep is NewTestAppCappedCache with torrents allowed to be saved to disk as keep says,
// on dir, which it leaves on Close, so a second app on the same dir is the first restarted.
// client, if not nil, gets the torrent client before the app loads any torrent it has saved.
func NewTestAppKeep(dir string, capacity int64, keep dtorrent.KeepOptions, client func(*atorrent.Client)) (*TestApp, error) {
	keep.Edges = filepath.Join(dir, "kept-edges")
	app, err := newTestApp(dir, nil, false, true, true, false, nil, testAppOption{
		torrent:       func(t *config.TorrentGlobal) { t.ReadTimeout = 30 },
		cacheCapacity: capacity,
		keep:          &keep,
		client:        client,
	})
	if app != nil {
		app.KeepTempDir = true
	}
	return app, err
}

// NewTestAppProtectedCache is NewTestAppCappedCache with percent of the capacity kept for
// files' start pieces, as protected_cache_percent keeps it.
func NewTestAppProtectedCache(capacity, percent int64, readTimeout int) (*TestApp, error) {
	return newTestApp("", nil, false, true, true, false, nil, testAppOption{
		torrent:        func(t *config.TorrentGlobal) { t.ReadTimeout = readTimeout },
		cacheCapacity:  capacity,
		protectPercent: percent,
	})
}

// NewTestAppCappedCache is NewTestAppProductionStorage reaching peers only through dialers the
// caller adds, with its piece cache limited to capacity bytes as global_cache_size limits it, so
// reads can outlast the pieces the cache evicts. readTimeout is the read timeout in seconds.
func NewTestAppCappedCache(capacity int64, readTimeout int) (*TestApp, error) {
	return newTestApp("", nil, false, true, true, false, nil, testAppOption{
		torrent:       func(t *config.TorrentGlobal) { t.ReadTimeout = readTimeout },
		cacheCapacity: capacity,
	})
}

// NewTestAppSwarm is NewTestAppNoDefaultDialer for a Swarm: it reaches the Swarm's peers
// through the Swarm's dialer, added before the app loads any torrent it has saved, and has
// the torrent settings a production config gets by default (see config.AddDefaults and the
// config template) rather than the test-friendly ones: no seeding, and 25 connections per
// torrent. mod, if not nil, changes them further, e.g. to compare a connection limit.
//
// dir "" keeps everything in memory. Otherwise the app keeps its torrent database, data
// and peer ID in dir and leaves it on Close, so a second app on the same dir is the first
// restarted.
func NewTestAppSwarm(s *Swarm, dir string, mod func(*config.TorrentGlobal)) (*TestApp, error) {
	o := testAppOption{
		torrent: func(t *config.TorrentGlobal) {
			t.Seed = false
			t.MaxConnsPerTorrent = 25
			if mod != nil {
				mod(t)
			}
		},
		client: func(c *atorrent.Client) { c.AddDialer(s.Dialer) },
	}
	app, err := newTestApp(dir, nil, dir == "", true, false, false, nil, o)
	if app != nil {
		app.KeepTempDir = dir != ""
	}
	return app, err
}

// NewTestAppDHT is NewTestApp with DHT on, as it is by default, but no nodes to start from, so it
// stays offline. An add waits a second for a magnet's metadata, then goes on without it.
func NewTestAppDHT() (*TestApp, error) {
	return newTestApp("", nil, true, false, false, false, nil, testAppOption{
		torrent: func(t *config.TorrentGlobal) {
			t.DisableDHT = false
			t.AddTimeout = 1
		},
		clientConfig: func(cc *atorrent.ClientConfig) {
			cc.DhtStartingNodes = func(string) dht.StartingNodesGetter {
				return func() ([]dht.Addr, error) { return nil, nil }
			}
		},
	})
}

func newTestApp(tempDir string, limit *int64, inMemory bool, disableDefaultDialer bool, resourcePieces bool, responsiveReads bool, httpDialContext func(ctx context.Context, network, addr string) (net.Conn, error), opts ...testAppOption) (*TestApp, error) {
	actualTempDir := tempDir
	if actualTempDir == "" {
		var err error
		actualTempDir, err = os.MkdirTemp("", "distribyted-test-auto")
		if err != nil {
			return nil, err
		}
	}

	conf := &config.Root{
		Torrent: &config.TorrentGlobal{
			MetadataFolder:         actualTempDir,
			AddTimeout:             120,
			ReadTimeout:            120,
			ContinueWhenAddTimeout: true,
			GlobalCacheSize:        100,
			DisableIPv6:            true,
			DisableUTP:             true,
			DisableTCP:             disableDefaultDialer,
			DisableUPnP:            true,
			DisableDHT:             true,
			ListenPort:             -1,
			Seed:                   true,
			ResponsiveReads:        responsiveReads,
		},
		HTTPGlobal: &config.HTTPGlobal{
			Port:   0, // random
			IP:     "127.0.0.1",
			HTTPFS: true,
			User:   "test",
			Pass:   "test",
		},
		WebDAV: &config.WebDAVGlobal{
			Port: 0, // random
			User: "test",
			Pass: "test",
		},
	}

	for _, o := range opts {
		if o.torrent != nil {
			o.torrent(conf.Torrent)
		}
		if o.keep != nil {
			for r, f := range o.keep.Routes {
				conf.Routes = append(conf.Routes, &config.Route{Name: r, SaveFolder: f})
			}
		}
	}

	var st storage.ClientImpl
	var fc *filecache.Cache
	var pieces *dtorrent.PieceCache
	var pc storage.PieceCompletion
	switch {
	case inMemory:
		// Pure in-memory storage for torrent data
		st = NewMapClientImpl()
	case resourcePieces:
		cf := filepath.Join(actualTempDir, "cache")
		var err error
		fc, err = dtorrent.NewFileCache(cf)
		if err != nil {
			return nil, err
		}
		// Block until filecache's background rescan goroutine releases the
		// mutex, or concurrent piece writes stall behind it early on.
		_ = fc.Info()

		// Mirrors cmd/distribyted/main.go's production storage, capacity
		// wiring included. See NewTestAppProductionStorage's doc comment
		// for why this exists as a separate path from the default below,
		// and for a known reliability caveat with this storage backend.
		capFunc := func() (int64, bool) { return -1, false }
		var capacity, protect int64
		for _, o := range opts {
			if o.cacheCapacity != 0 {
				capacity = o.cacheCapacity
			}
			if o.protectPercent != 0 {
				protect = o.protectPercent
			}
		}
		st = storage.NewResourcePiecesOpts(fc.AsResourceProvider(), storage.ResourcePiecesOpts{Capacity: &capFunc})
		pieces = dtorrent.NewPieceCache(fc)
		if capacity != 0 {
			// as cmd/distribyted wires it
			pieces, err = dtorrent.OpenPieceCache(cf, filepath.Join(actualTempDir, "cache-protected"), protect)
			if err != nil {
				return nil, err
			}
			fc = pieces.Main()
			pieces.SetCapacity(capacity)
			partial, err := dtorrent.NewFileCache(filepath.Join(actualTempDir, "cache-partial"))
			if err != nil {
				return nil, err
			}
			_ = partial.Info()
			st = dtorrent.PieceStorage(pieces, partial, time.Minute)
		}
	default:
		cf := filepath.Join(actualTempDir, "cache")
		var err error
		fc, err = dtorrent.NewFileCache(cf)
		if err != nil {
			return nil, err
		}
		// Block until filecache's background rescan goroutine releases the mutex.
		// Without this, concurrent writes (piece chunks) block on the mutex while
		// rescan holds it, delaying piece completion under -race and many goroutines.
		_ = fc.Info()
		pieces = dtorrent.NewPieceCache(fc)

		pcp := filepath.Join(actualTempDir, "piece-completion")
		if err := os.MkdirAll(pcp, 0o744); err != nil {
			return nil, err
		}
		pc, err = storage.NewBoltPieceCompletion(pcp)
		if err != nil {
			return nil, err
		}

		// Use FileWithCompletion (file-based + BoltDB) instead of ResourcePieces
		// (filecache). ResourcePieces has a race under -race: MarkComplete renames
		// the piece file before the data is fully readable, causing unexpected EOF.
		// FileWithCompletion only renames at the per-file level (all pieces done),
		// so there is no piece-level rename race. NewTestAppProductionStorage uses
		// ResourcePieces directly for benchmarks that need the real behavior and
		// deliberately don't run under -race.
		pieceDir := filepath.Join(actualTempDir, "pieces")
		if err := os.MkdirAll(pieceDir, 0o744); err != nil {
			return nil, err
		}
		st = storage.NewFileWithCompletion(pieceDir, pc)
	}

	var ls *limitStorage
	if limit != nil {
		ls = &limitStorage{ClientImpl: st, limitBytes: *limit}
		st = ls
	}

	// The store is never called (see noopBEP44Store); use a no-op to
	// avoid opening a badger DB whose internal goroutines can hang on close.
	fis := noopBEP44Store{}

	idPath := ""
	if !inMemory {
		idPath = filepath.Join(actualTempDir, "ID")
	}
	id, _ := dtorrent.GetOrCreatePeerID(idPath)

	// the settings as cmd/distribyted has them, from a file with what this app is configured with
	settingsPath := filepath.Join(actualTempDir, "config.yaml")
	b, err := yaml.Marshal(conf)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(settingsPath, b, 0o600); err != nil {
		return nil, err
	}
	ch := config.NewHandler(settingsPath)
	if _, err := ch.Get(); err != nil {
		return nil, err
	}
	speed := dtorrent.NewSpeed(filepath.Join(actualTempDir, "speed.json"))
	speed.Set(ch.Now().Torrent)

	clientOpts := []func(*atorrent.ClientConfig){speed.Limit, func(cc *atorrent.ClientConfig) { cc.KeepAliveTimeout = writerWakeInterval }}
	if httpDialContext != nil {
		clientOpts = append(clientOpts, func(cc *atorrent.ClientConfig) { cc.HTTPDialContext = httpDialContext })
	}
	for _, o := range opts {
		if o.clientConfig != nil {
			clientOpts = append(clientOpts, o.clientConfig)
		}
	}
	c, err := testport.Listen(func(port int) (*atorrent.Client, error) {
		return dtorrent.NewClient(st, fis, conf.Torrent, id, append(clientOpts, listenOn(port))...)
	})
	if err != nil {
		return nil, err
	}

	for _, o := range opts {
		if o.client != nil {
			o.client(c)
		}
	}

	ss := dtorrent.NewStats()
	dbPath := ""
	if !inMemory {
		dbPath = filepath.Join(actualTempDir, "magnetdb")
	}
	dbl, err := loader.NewDB(dbPath)
	if err != nil {
		return nil, err
	}

	tm := dtorrent.NewTimings()
	ts := dtorrent.NewService(nil, dbl, ss, dtorrent.ClientWrapper{Client: c},
		conf.Torrent.AddTimeout,
		conf.Torrent.ReadTimeout,
		conf.Torrent.ContinueWhenAddTimeout,
		conf.Torrent.ResponsiveReads,
		tm,
	)

	if err := ts.KeepPauses(filepath.Join(actualTempDir, "paused.json")); err != nil {
		return nil, err
	}
	ts.SetKeepLimits(dtorrent.KeepLimitsOf(ch.Now().Torrent))
	ch.OnChange(func(now *config.Root) {
		speed.Set(now.Torrent)
		ts.SetKeepLimits(dtorrent.KeepLimitsOf(now.Torrent))
	})
	for _, o := range opts {
		if o.keep != nil {
			if err := ts.KeepCopies(pieces, *o.keep); err != nil {
				return nil, err
			}
		}
	}
	fss, _ := ts.Load()
	cfs, _ := fs.NewContainerFs(fss)

	ts.OnRouteAdded(func(p string, fss fs.Filesystem) {
		_ = cfs.AddFS(p, fss)
	})
	dtorrent.PersistLinks(ts, cfs)
	cfs.OnLastReferenceRemoved(func(hash string) {
		_ = ts.RemoveUnlinked(hash)
	})
	ts.OnTorrentRemoved(func(h string) {
		cfs.RemoveByHash(h)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		if err != nil {
			cancel()
		}
	}()

	app := &TestApp{
		Config:       conf,
		Client:       c,
		Service:      ts,
		Stats:        ss,
		Timings:      tm,
		FS:           cfs,
		TempDir:      actualTempDir,
		Cache:        fc,
		Pieces:       pieces,
		LimitStorage: ls,
		db:           dbl,
		pc:           pc,
		ctx:          ctx,
		cancel:       cancel,
	}

	// The same restore main.go runs. Tracked by app.linkRetryWg so Close() can wait for it
	// to observe ctx.Done() before closing db: a retry after that would panic inside badger.
	app.Restorer = dtorrent.NewLinkRestorer(ts, cfs, 30*time.Second)
	if err = app.Restorer.Start(); err != nil {
		return nil, err
	}
	app.linkRetryWg.Add(1)
	go func() {
		defer app.linkRetryWg.Done()
		app.Restorer.Run(ctx)
	}()

	// Start servers
	httpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	httpAddr := httpListener.Addr().String()

	webDavListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	webDavAddr := webDavListener.Addr().String()
	_, webDavPortStr, _ := net.SplitHostPort(webDavAddr)
	var webDavPort int
	_, _ = fmt.Sscanf(webDavPortStr, "%d", &webDavPort)

	httpfs := dtorrent.NewHTTPFS(cfs)

	h, err := dhttp.NewHandler(pieces, ss, ts, ch, nil, httpfs, "", conf, "/fuse", cfs, dhttp.WithSpeed(speed))
	if err != nil {
		return nil, err
	}

	httpServer := &http.Server{Handler: h, Addr: httpAddr}
	go func() {
		_ = httpServer.Serve(httpListener)
	}()

	go func() {
		if err := webdav.NewWebDAVServerWithListener(webDavListener, cfs, conf.WebDAV.User, conf.WebDAV.Pass); err != nil {
			log.Warn().Err(err).Msg("WebDAV server stopped")
		}
	}()

	app.HTTPAddr = httpAddr
	app.WebDavAddr = webDavAddr
	app.httpServer = httpServer

	return app, nil
}

// HTTPClient returns an *http.Client already logged in against this app's
// HTTP server (qBittorrent-compatible session cookie), memoized across calls.
func (a *TestApp) HTTPClient() (*http.Client, error) {
	if a.httpClient != nil {
		return a.httpClient, nil
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Jar: jar}

	form := url.Values{"username": {a.Config.HTTPGlobal.User}, "password": {a.Config.HTTPGlobal.Pass}}
	resp, err := client.PostForm("http://"+a.HTTPAddr+"/api/v2/auth/login", form)
	if err != nil {
		return nil, err
	}
	_ = resp.Body.Close()

	a.httpClient = client
	return client, nil
}

func (a *TestApp) Close() {
	if a.cancel != nil {
		a.cancel()
	}
	// Must finish before db is closed below: a link-retry goroutine that
	// hasn't yet noticed ctx.Done() can still be mid-flight into
	// db.AddLink/db.Sync().
	a.linkRetryWg.Wait()
	if a.httpServer != nil {
		_ = a.httpServer.Shutdown(context.Background())
	}
	// as main.go's shutdown does, before the client's connections go
	a.Service.StopKeeping()
	a.Service.RecordPeers()
	a.Client.Close()
	a.Timings.Close()
	if a.pc != nil {
		_ = a.pc.Close()
	}
	if a.db != nil {
		_ = a.db.Close()
	}
	if a.TempDir != "" && !a.KeepTempDir {
		_ = os.RemoveAll(a.TempDir)
	}
}

func listenOn(port int) func(*atorrent.ClientConfig) {
	return func(c *atorrent.ClientConfig) { c.ListenPort = port }
}
