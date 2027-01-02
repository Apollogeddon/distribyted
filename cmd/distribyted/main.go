package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // the image has none, and slower_hours go by TZ

	"github.com/anacrolix/torrent/storage"
	"github.com/rs/zerolog/log"
	"github.com/urfave/cli/v2"

	"github.com/Apollogeddon/distribyted/internal/config"
	"github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/Apollogeddon/distribyted/internal/fuse"
	"github.com/Apollogeddon/distribyted/internal/http"
	dlog "github.com/Apollogeddon/distribyted/internal/log"
	"github.com/Apollogeddon/distribyted/internal/torrent"
	"github.com/Apollogeddon/distribyted/internal/torrent/loader"
	"github.com/Apollogeddon/distribyted/internal/webdav"
)

const (
	configFlag     = "config"
	fuseAllowOther = "fuse-allow-other"
	portFlag       = "http-port"
	webDAVPortFlag = "webdav-port"
	ipFlag         = "http-ip"
	webDAVIPFlag   = "webdav-ip"
)

var (
	itemStoreTTL = 2 * time.Hour
	// how long a cached piece may keep failing reads before it's downloaded again
	readGiveUpAfter = time.Minute
)

var Version = "dev"

// what a test of a whole run stands in for
var (
	notifySignals = signal.Notify
	exit          = os.Exit
)

func main() {
	if err := newApp().Run(os.Args); err != nil {
		log.Fatal().Err(err).Msg("problem starting application")
	}
}

func newApp() *cli.App {
	return &cli.App{
		Name:      "distribyted",
		Usage:     "Torrent client with on-demand file downloading as a filesystem.",
		ArgsUsage: "[config file]",
		Version:   Version,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    configFlag,
				Value:   defaultConfigPath,
				EnvVars: []string{"DISTRIBYTED_CONFIG"},
				Usage:   "YAML file containing distribyted configuration; it can also be given as the one argument.",
			},
			&cli.IntFlag{
				Name:    portFlag,
				Value:   config.DefaultHTTPPort,
				EnvVars: []string{"DISTRIBYTED_HTTP_PORT"},
				Usage:   "HTTP port for web interface.",
			},
			&cli.IntFlag{
				Name:    webDAVPortFlag,
				Value:   config.DefaultWebDAVPort,
				EnvVars: []string{"DISTRIBYTED_WEBDAV_PORT"},
				Usage:   "Port used for WebDAV interface.",
			},
			&cli.StringFlag{
				Name:    ipFlag,
				EnvVars: []string{"DISTRIBYTED_HTTP_IP"},
				Usage:   "Address the web interface listens on, over the config's http.ip (default 127.0.0.1; 0.0.0.0 for every address).",
			},
			&cli.StringFlag{
				Name:    webDAVIPFlag,
				EnvVars: []string{"DISTRIBYTED_WEBDAV_IP"},
				Usage:   "Address WebDAV listens on, over the config's webdav.ip (default 127.0.0.1; 0.0.0.0 for every address).",
			},
			&cli.BoolFlag{
				Name:    fuseAllowOther,
				Value:   false,
				EnvVars: []string{"DISTRIBYTED_FUSE_ALLOW_OTHER"},
				Usage:   "Allow other users to access all fuse mountpoints. You need to add user_allow_other flag to /etc/fuse.conf file.",
			},
		},

		Action: func(c *cli.Context) error {
			// a port given on the command line or in the environment overrides the config
			// file; 0 means use the config's (the flags' defaults match the config defaults)
			o := overrides{httpIP: c.String(ipFlag), webDAVIP: c.String(webDAVIPFlag), fuseAllowOther: c.Bool(fuseAllowOther)}
			o.http, o.webDAV = logins()
			if c.IsSet(portFlag) {
				o.httpPort = c.Int(portFlag)
			}
			if c.IsSet(webDAVPortFlag) {
				o.webDAVPort = c.Int(webDAVPortFlag)
			}
			path, err := configPath(c.Args().Slice(), c.String(configFlag), c.IsSet(configFlag))
			if errors.Is(err, errUsage) {
				_ = cli.ShowAppHelp(c)
			}
			if err == nil {
				err = load(path, o)
			}

			// stop program execution on errors to avoid flashing consoles
			if err != nil && runtime.GOOS == "windows" {
				log.Error().Err(err).Msg("problem starting application")
				fmt.Print("Press 'Enter' to continue...") //nolint:forbidigo // Windows interactive pause, not a log statement
				_, _ = bufio.NewReader(os.Stdin).ReadBytes('\n')
			}

			return err
		},

		Commands: []*cli.Command{
			{
				Name:  "healthcheck",
				Usage: "Exit 0 if a running distribyted's web server answers /healthz (or /readyz with --ready), for container health checks.",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:  "ready",
						Usage: "Check /readyz, which also waits for the FUSE mount, in place of /healthz.",
					},
				},
				Action: func(c *cli.Context) error {
					var port int
					if c.IsSet(portFlag) {
						port = c.Int(portFlag)
					}
					return healthcheck(c.String(configFlag), c.String(ipFlag), port, c.Bool("ready"))
				},
			},
		},

		HideHelpCommand: true,
	}
}

const defaultConfigPath = "./distribyted-data/config/config.yaml"

// errUsage marks a command line distribyted can't make sense of.
var errUsage = errors.New("usage")

// configPath is the configuration file to load: --config (or DISTRIBYTED_CONFIG), or the one
// argument. Anything else on the command line is refused rather than ignored, so a mistyped
// flag or a second path doesn't silently start on the default configuration. The argument
// must look like a configuration file or name one that exists: a missing configuration is
// written from the template, so a mistyped command (`distribyted version`) would otherwise
// start the server and leave a file of that name behind.
func configPath(args []string, flagValue string, flagSet bool) (string, error) {
	switch {
	case len(args) == 0:
		return flagValue, nil
	case len(args) > 1:
		return "", fmt.Errorf("%w: unexpected arguments %q: give one configuration file, and flags before it", errUsage, args)
	case !looksLikeConfig(args[0]):
		return "", fmt.Errorf("%w: unknown command or argument %q: a configuration file ends in .yaml, .yml or .json, or already exists", errUsage, args[0])
	case flagSet && flagValue != args[0]:
		return "", fmt.Errorf("%w: two configuration files, %q from --config or DISTRIBYTED_CONFIG and %q: give one", errUsage, flagValue, args[0])
	}
	return args[0], nil
}

func looksLikeConfig(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".yaml", ".yml", ".json":
		return true
	}
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

type storageLayer struct {
	fc  *torrent.PieceCache
	pc  storage.PieceCompletion
	st  storage.ClientImpl
	fis *torrent.FileItemStore
	id  [20]byte
}

func initStorageLayer(conf *config.Root) (storageLayer, error) {
	if err := os.MkdirAll(conf.Torrent.MetadataFolder, 0o750); err != nil {
		return storageLayer{}, fmt.Errorf("error creating metadata folder: %w", err)
	}

	cf := filepath.Join(conf.Torrent.MetadataFolder, "cache")
	// files' starts, kept apart from the rest (protected_cache_percent)
	fc, err := torrent.OpenPieceCache(cf, filepath.Join(conf.Torrent.MetadataFolder, "cache-protected"),
		conf.Torrent.ProtectedCachePercent)
	if err != nil {
		return storageLayer{}, fmt.Errorf("error creating cache: %w", err)
	}

	pcp := filepath.Join(conf.Torrent.MetadataFolder, "piece-completion")
	if err := os.MkdirAll(pcp, 0o750); err != nil {
		return storageLayer{}, fmt.Errorf("error creating piece completion folder: %w", err)
	}

	pc, err := storage.NewBoltPieceCompletion(pcp)
	if err != nil {
		return storageLayer{}, fmt.Errorf("error creating piece completion db: %w", err)
	}

	// pieces still downloading, out of reach of fc's eviction (torrent.PieceStorage)
	partial, err := torrent.NewFileCache(filepath.Join(conf.Torrent.MetadataFolder, "cache-partial"))
	if err != nil {
		return storageLayer{}, fmt.Errorf("error creating partial piece cache: %w", err)
	}

	// the same on every platform, so global_cache_size and the read guard apply on Windows too;
	// fc's capacity is set below, once startup completes
	st := torrent.PieceStorage(fc, partial, readGiveUpAfter)

	fis, err := torrent.NewFileItemStore(filepath.Join(conf.Torrent.MetadataFolder, "items"), itemStoreTTL)
	if err != nil {
		return storageLayer{}, fmt.Errorf("error starting item store: %w", err)
	}

	id, err := torrent.GetOrCreatePeerID(filepath.Join(conf.Torrent.MetadataFolder, "ID"))
	if err != nil {
		return storageLayer{}, fmt.Errorf("error creating node ID: %w", err)
	}

	return storageLayer{fc: fc, pc: pc, st: st, fis: fis, id: id}, nil
}

func startFUSEMount(mh *fuse.Handler, cfs *fs.ContainerFs, fusePath string) {
	go func() {
		if mh == nil {
			return
		}
		forceUnmount(fusePath)
		if err := mh.Mount(cfs); err != nil {
			log.Info().Err(err).Msg("error mounting filesystems")
		}
	}()
}

func startWebDAVMount(conf *config.Root, cfs *fs.ContainerFs) {
	go func() {
		if conf.WebDAV == nil {
			log.Warn().Msg("webDAV configuration not found!")
			return
		}
		if err := webdav.NewWebDAVServer(cfs, conf.WebDAV.IP, conf.WebDAV.Port, conf.WebDAV.User, conf.WebDAV.Pass); err != nil {
			log.Error().Err(err).Msg("error starting webDAV")
		}
	}()
}

// overrides are the settings the command line or the environment give over the config file;
// a zero value leaves the config's.
type overrides struct {
	httpPort, webDAVPort int
	httpIP, webDAVIP     string
	fuseAllowOther       bool
	http, webDAV         login
}

// login is a user and password from the environment, which keeps them out of a config file that others can read.
type login struct{ user, pass string }

func (l login) over(user, pass *string) {
	*user, *pass = cmp.Or(l.user, *user), cmp.Or(l.pass, *pass)
}

// logins reads the ones the environment gives. They are no flags, which every user of the machine could see.
func logins() (http, webDAV login) {
	of := func(section string) login {
		return login{os.Getenv("DISTRIBYTED_" + section + "_USER"), os.Getenv("DISTRIBYTED_" + section + "_PASS")}
	}
	return of("HTTP"), of("WEBDAV")
}

func (o overrides) apply(conf *config.Root) {
	if o.httpPort != 0 {
		conf.HTTPGlobal.Port = o.httpPort
	}
	if o.httpIP != "" {
		conf.HTTPGlobal.IP = o.httpIP
	}
	o.http.over(&conf.HTTPGlobal.User, &conf.HTTPGlobal.Pass)
	if conf.WebDAV != nil {
		o.webDAV.over(&conf.WebDAV.User, &conf.WebDAV.Pass)
		if o.webDAVPort != 0 {
			conf.WebDAV.Port = o.webDAVPort
		}
		if o.webDAVIP != "" {
			conf.WebDAV.IP = o.webDAVIP
		}
	}
}

func load(configPath string, o overrides) error {
	ch := config.NewHandler(configPath)

	conf, err := ch.Get()
	if err != nil {
		return fmt.Errorf("error loading configuration: %w", err)
	}

	o.apply(conf)
	if err := config.Validate(conf); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	dlog.Load(conf.Log)
	for _, section := range config.Exposed(conf) {
		log.Warn().Str("section", section).
			Msg("listening beyond this machine, and logins travel in plain HTTP: set " + section + ".ip to 127.0.0.1 unless other machines need it")
	}

	sl, err := initStorageLayer(conf)
	if err != nil {
		return err
	}

	speed := torrent.NewSpeed(filepath.Join(conf.Torrent.MetadataFolder, "speed.json"))
	speed.Set(conf.Torrent)
	c, err := torrent.NewClient(sl.st, sl.fis, conf.Torrent, sl.id, speed.Limit)
	if err != nil {
		return fmt.Errorf("error starting torrent client: %w", err)
	}

	if !conf.Torrent.Seed && len(conf.Servers) > 0 {
		log.Warn().Msg("seeding is disabled in configuration, but 'servers' are configured. Local folders will not be shared with the swarm.")
	}

	var servers []*torrent.Server
	for _, s := range conf.Servers {
		server := torrent.NewServer(c, sl.pc, s)
		servers = append(servers, server)
		if err := server.Start(); err != nil {
			return fmt.Errorf("error starting server: %w", err)
		}
	}

	cl := loader.NewConfig(conf.Routes)
	fl := loader.NewFolder(conf.Routes)
	ss := torrent.NewStats()

	dbl, err := loader.NewDB(filepath.Join(conf.Torrent.MetadataFolder, "magnetdb"))
	if err != nil {
		return fmt.Errorf("error starting magnet database: %w", err)
	}
	for _, r := range conf.Routes {
		for _, prev := range r.PreviousNames {
			torrents, links, err := dbl.RenameRoute(prev, r.Name)
			if err != nil {
				return fmt.Errorf("moving route %q to %q: %w", prev, r.Name, err)
			}
			if torrents+links > 0 {
				log.Info().Str("from", prev).Str("to", r.Name).Int("torrents", torrents).Int("links", links).
					Msg("moved a renamed route's torrents and links")
			}
		}
	}

	tm := torrent.NewTimings()
	ts := torrent.NewService([]loader.Loader{cl, fl}, dbl, ss, torrent.ClientWrapper{Client: c},
		conf.Torrent.AddTimeout,
		conf.Torrent.ReadTimeout,
		conf.Torrent.ContinueWhenAddTimeout,
		conf.Torrent.ResponsiveReads,
		tm,
	)

	ts.ShowArchivesAsFiles(config.RoutesWithArchivesAsFiles(conf.Routes)...)

	fusePath := "/distribyted-data/mount"
	if conf.Fuse != nil && conf.Fuse.Path != "" {
		fusePath = conf.Fuse.Path
	}
	if err := ts.KeepPauses(filepath.Join(conf.Torrent.MetadataFolder, "paused.json")); err != nil {
		log.Warn().Err(err).Msg("can't tell which torrents were paused, so none is")
	}
	ts.PauseWith(servers)
	ts.SetKeepLimits(torrent.KeepLimitsOf(conf.Torrent))
	if err := ts.KeepCopies(sl.fc, keepOptions(conf, fusePath)); err != nil {
		return err
	}

	var mh *fuse.Handler
	if conf.Fuse != nil {
		mh = fuse.NewHandler(o.fuseAllowOther || conf.Fuse.AllowOther, conf.Fuse.Path)
	}

	sigChan := make(chan os.Signal, 1)
	notifySignals(sigChan, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)

	var linkRetryWg sync.WaitGroup
	done := make(chan struct{})
	restoreCtx, stopRestore := context.WithCancel(context.Background())
	defer stopRestore()

	go func() {
		<-sigChan
		// Stop restoring links and wait for it to actually exit before closing
		// the databases below — a retry firing after close would panic inside
		// badger with a nil-pointer dereference.
		close(done)
		stopRestore()
		linkRetryWg.Wait()

		shutdownPlan{
			unmount: func() {
				if mh != nil {
					log.Info().Msg("unmounting fuse filesystem...")
					mh.Unmount()
				}
			},
			closeServers: func() {
				for _, s := range servers {
					if err := s.Close(); err != nil {
						log.Warn().Err(err).Msg("problem closing server")
					}
				}
			},
			stopKeeping: ts.StopKeeping,
			recordPeers: ts.RecordPeers,
			closeClient: func() {
				c.Close()
				tm.Close()
			},
			stores: []namedCloser{
				{"items database", sl.fis.Close},
				{"magnet database", dbl.Close},
				{"piece completion database", sl.pc.Close},
			},
		}.run()
		log.Info().Msg("exiting")
		exit(0)
	}()

	go runtimeStatsLogger(done)

	log.Info().Msg(fmt.Sprintf("setting cache size to %d MB", conf.Torrent.GlobalCacheSize))
	sl.fc.SetCapacity(conf.Torrent.GlobalCacheSize * 1024 * 1024)
	fs.SetPlayAheadCache(conf.Torrent.GlobalCacheSize * 1024 * 1024)
	fs.SetExtractLimit(max(conf.Torrent.ArchiveExtractLimit, 0) * 1024 * 1024)
	fs.SetProbeReadahead(conf.Torrent.ProbeReadahead)
	cacheSize := conf.Torrent.GlobalCacheSize
	// what the Setup page changes and needs no restart for
	ch.OnChange(func(now *config.Root) {
		t := now.Torrent
		speed.Set(t)
		ts.SetKeepLimits(torrent.KeepLimitsOf(t))
		ts.SetAddTimeout(t.AddTimeout)
		if t.GlobalCacheSize != cacheSize {
			cacheSize = t.GlobalCacheSize
			sl.fc.SetCapacity(cacheSize * 1024 * 1024)
			fs.SetPlayAheadCache(cacheSize * 1024 * 1024)
		}
		fs.SetExtractLimit(max(t.ArchiveExtractLimit, 0) * 1024 * 1024)
		fs.SetProbeReadahead(t.ProbeReadahead)
		dlog.SetDebug(now.Log.Debug)
	})
	go speed.Run(restoreCtx)

	fss, err := ts.Load()
	if err != nil {
		return fmt.Errorf("error when loading torrents: %w", err)
	}

	cfs, err := fs.NewContainerFs(fss)
	if err != nil {
		return fmt.Errorf("error creating container filesystem: %w", err)
	}

	// recorded as they're restored, so an older record of a link made from another link is
	// rewritten to what that link shows
	torrent.PersistLinks(ts, cfs)
	torrent.PrepareNextEpisodes(ts, cfs)
	// a link waits for its torrent, which, without saved metadata, waits up to add_timeout
	restorer := torrent.NewLinkRestorer(ts, cfs, time.Duration(conf.Torrent.AddTimeout)*time.Second+30*time.Second)
	if err := restorer.Start(); err != nil {
		log.Warn().Err(err).Msg("problem loading links from database")
	}
	linkRetryWg.Add(1)
	go func() {
		defer linkRetryWg.Done()
		restorer.Run(restoreCtx)
	}()

	cfs.OnLastReferenceRemoved(func(hash string) {
		if err := ts.RemoveUnlinked(hash); err != nil {
			log.Warn().Err(err).Str(dlog.KeyHash, hash).Msg("problem removing torrent after its last reference was deleted")
		}
	})

	ts.OnTorrentRemoved(func(h string) {
		log.Info().Str(dlog.KeyHash, h).Msg("cascading torrent removal to virtual links")
		cfs.RemoveByHash(h)
	})

	ts.OnRouteAdded(func(p string, fss fs.Filesystem) {
		log.Info().Str(dlog.KeyPath, p).Msg("dynamically adding new route to filesystem")
		if err := cfs.AddFS(p, fss); err != nil {
			log.Error().Err(err).Str(dlog.KeyPath, p).Msg("the new route can't be mounted: something else is already at its path")
		}
	})

	startFUSEMount(mh, cfs, fusePath)
	startWebDAVMount(conf, cfs)

	httpfs := torrent.NewHTTPFS(cfs)
	logFilename := filepath.Join(conf.Log.Path, dlog.FileName)

	// the HTTP server starts once the torrent client is up and the routes have loaded, so what's
	// left to wait for is the FUSE mount, when there is one, and the links, so a library
	// scanning the mount once it's ready doesn't find them missing
	ready := func() bool { return (mh == nil || mh.Mounted()) && restorer.Ready() }

	opts := []http.HandlerOption{http.WithReadiness(ready), http.WithWaitingLinks(restorer.Waiting), http.WithLoading(ts.Loading), http.WithSpeed(speed)}
	if mh != nil {
		opts = append(opts, http.WithMount(mh.Mounted))
	}
	err = http.New(sl.fc, ss, ts, ch, servers, httpfs, logFilename, conf, fusePath, cfs, opts...)
	if err != nil {
		log.Error().Err(err).Msg("error initializing HTTP server")
	}
	return err
}

// keepOptions are where torrents may be saved to (torrents/setLocation). The mount and the
// metadata aren't, even within a folder that is.
func keepOptions(conf *config.Root, fusePath string) torrent.KeepOptions {
	o := torrent.KeepOptions{
		Folders: conf.Torrent.SaveFolders,
		Routes:  config.SaveFolders(conf.Routes),
		Edges:   filepath.Join(conf.Torrent.MetadataFolder, "kept-edges"),
		Renamed: map[string]string{},
	}
	for _, r := range conf.Routes {
		for _, prev := range r.PreviousNames {
			o.Renamed[prev] = r.Name
		}
	}
	for _, f := range []string{fusePath, conf.Torrent.MetadataFolder} {
		if abs, err := filepath.Abs(f); err == nil {
			o.Never = append(o.Never, abs)
		}
	}
	return o
}

// shutdownPlan stops everything in an order where nothing is used once it's closed: peers are
// saved while the client is still up, and the client, which reads and writes the stores, is
// closed before them.
type shutdownPlan struct {
	unmount      func()
	closeServers func()
	stopKeeping  func()
	recordPeers  func()
	closeClient  func()
	stores       []namedCloser
}

type namedCloser struct {
	name  string
	close func() error
}

func (p shutdownPlan) run() {
	p.unmount()
	log.Info().Msg("closing servers...")
	p.closeServers()
	log.Info().Msg("pausing torrents being saved to disk...")
	p.stopKeeping()
	log.Info().Msg("saving the torrents' good peers...")
	p.recordPeers()
	log.Info().Msg("closing torrent client...")
	p.closeClient()
	for _, s := range p.stores {
		log.Info().Msgf("closing %s...", s.name)
		if err := s.close(); err != nil {
			log.Warn().Err(err).Msgf("problem closing %s", s.name)
		}
	}
}

const runtimeStatsInterval = 5 * time.Minute

// runtimeStatsLogger periodically logs goroutine count and stack memory
// usage. A stuck torrent read that blows its deadline gets abandoned
// rather than left to hang the mount (see internal/fs/torrent.go's
// readAtWrapper), but the abandoned goroutine itself keeps running until
// its underlying read eventually returns — or, for a piece that can never
// complete, forever, slowly growing its stack. That's otherwise invisible
// short of attaching a profiler; this line is the cheap early-warning
// signal that goroutines/stack memory are climbing instead of plateauing.
func runtimeStatsLogger(done <-chan struct{}) {
	ticker := time.NewTicker(runtimeStatsInterval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			log.Info().
				Int("goroutines", runtime.NumGoroutine()).
				Uint64("stack_sys_mb", ms.StackSys/1024/1024).
				Uint64("heap_alloc_mb", ms.HeapAlloc/1024/1024).
				Msg("runtime stats")
		}
	}
}

func forceUnmount(mnt string) {
	if runtime.GOOS == "windows" {
		return
	}
	// Try both fusermount and umount — errors are expected and irrelevant here
	_ = exec.Command("fusermount", "-uz", mnt).Run()
	_ = exec.Command("umount", "-l", mnt).Run()
}
