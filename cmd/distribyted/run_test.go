package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/config"
	"github.com/Apollogeddon/distribyted/internal/torrent/loader"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// keepLogger puts back the logger that load replaces.
func keepLogger(t *testing.T) {
	t.Helper()
	logger, level, format := log.Logger, zerolog.GlobalLevel(), zerolog.TimeFieldFormat
	t.Cleanup(func() {
		log.Logger = logger
		zerolog.SetGlobalLevel(level)
		zerolog.TimeFieldFormat = format
	})
}

func status(url string, edit ...func(*http.Request)) int {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0
	}
	for _, e := range edit {
		e(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// TestRun starts distribyted as the command line does, without a mount, and stops it as a
// container runtime does: it serves once it's ready, and leaves its databases closed, with
// everything it was given still in them.
func TestRun(t *testing.T) {
	keepLogger(t)
	dir := t.TempDir()
	meta := filepath.Join(dir, "metadata")

	// a torrent whose metadata is known, and a link to it, from before the route was renamed
	info, err := bencode.Marshal(metainfo.Info{Name: "film.mkv", PieceLength: 16 << 10, Length: 100, Pieces: make([]byte, 20)})
	require.NoError(t, err)
	hash := metainfo.HashBytes(info).HexString()
	db, err := loader.NewDB(filepath.Join(meta, "magnetdb"))
	require.NoError(t, err)
	require.NoError(t, db.AddMagnet("old", "magnet:?xt=urn:btih:"+hash))
	require.NoError(t, db.SaveInfo(hash, info))
	require.NoError(t, db.AddLink("/old/film.mkv", "/library/film.mkv"))
	require.NoError(t, db.Close())

	shared := filepath.Join(dir, "shared")
	require.NoError(t, os.MkdirAll(shared, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(shared, "a.txt"), []byte("a"), 0o600))

	httpPort, davPort := freePort(t), freePort(t)
	conf := writeConfig(t, fmt.Sprintf(`
log: {debug: true}
http: {disable_auth: true, port: 1}
webdav: {port: 1, user: u, pass: p}
torrent:
  metadata_folder: '%s'
  global_cache_size: 64
  listen_port: -1
  ip: 127.0.0.1
  disable_ipv6: true
  disable_utp: true
  disable_upnp: true
  disable_dht: true
routes: [{name: films, previous_names: [old]}]
servers: [{name: shared, path: '%s'}]
`, meta, shared))

	signals, exited := make(chan chan<- os.Signal, 1), make(chan int, 1)
	notifySignals = func(c chan<- os.Signal, _ ...os.Signal) { signals <- c }
	exit = func(code int) { exited <- code }
	stopped := make(chan error, 1)
	// the web server isn't closed on the way out, which ends the process, so this goes on
	go func() {
		stopped <- newApp().Run([]string{"distribyted", "--http-port", fmt.Sprint(httpPort), "--webdav-port", fmt.Sprint(davPort), conf})
	}()

	base := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	require.Eventually(t, func() bool {
		select {
		case err := <-stopped:
			require.NoError(t, err, "it stopped while starting")
		default:
		}
		return status(base+"/healthz") == http.StatusOK
	}, 30*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return status(base+"/readyz") == http.StatusOK }, 10*time.Second, 20*time.Millisecond,
		"the link is restored")
	require.Equal(t, http.StatusOK, status(base+"/api/fs/library"))
	require.NoError(t, newApp().Run([]string{"distribyted", "--http-port", fmt.Sprint(httpPort), "healthcheck"}))
	dav := fmt.Sprintf("http://127.0.0.1:%d/", davPort)
	require.Eventually(t, func() bool { return status(dav) == http.StatusUnauthorized }, 10*time.Second, 20*time.Millisecond)

	(<-signals) <- syscall.SIGTERM
	select {
	case code := <-exited:
		require.Zero(t, code)
	case <-time.After(30 * time.Second):
		t.Fatal("it didn't stop")
	}

	db, err = loader.NewDB(filepath.Join(meta, "magnetdb"))
	require.NoError(t, err, "still open")
	defer func() { _ = db.Close() }()
	routes, err := db.RoutesOf(hash)
	require.NoError(t, err)
	require.Equal(t, []string{"films"}, routes)
	links, err := db.ListLinks()
	require.NoError(t, err)
	require.Equal(t, map[string]string{"library/film.mkv": "/films/film.mkv"}, links)
	sl, err := initStorageLayer(config.AddDefaults(&config.Root{Torrent: &config.TorrentGlobal{MetadataFolder: meta}}))
	require.NoError(t, err, "the other databases are closed too")
	require.NoError(t, sl.fis.Close())
	require.NoError(t, sl.pc.Close())
}

func TestRun_RefusesToStart(t *testing.T) {
	keepLogger(t)
	taken := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(taken, nil, 0o600))
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"unknown command":  {[]string{"version"}, "unknown command"},
		"unreadable":       {[]string{writeConfig(t, "http: [")}, "error loading configuration"},
		"no login":         {[]string{writeConfig(t, "http: {port: 1}")}, "invalid configuration"},
		"port not a port":  {[]string{"--http-port", "70000", writeConfig(t, "http: {disable_auth: true}")}, "http.port 70000"},
		"no metadata path": {[]string{writeConfig(t, "http: {disable_auth: true}\ntorrent: {metadata_folder: '"+taken+"'}")}, "metadata folder"},
	} {
		t.Run(name, func(t *testing.T) {
			app := newApp()
			app.Writer = io.Discard
			require.ErrorContains(t, app.Run(append([]string{"distribyted"}, c.args...)), c.want)
		})
	}
}

// Anything in the way of what's kept in the metadata folder stops the start, and names it.
func TestStorageLayer_SomethingInTheWay(t *testing.T) {
	for in, want := range map[string]string{
		"piece-completion": "piece completion folder",
		"items":            "item store",
	} {
		// not t.TempDir: a start that failed leaves what it opened to the end of the process,
		// which on Windows can't be removed
		dir, err := os.MkdirTemp("", "distribyted-start")
		require.NoError(t, err)
		defer func() { _ = os.RemoveAll(dir) }()
		require.NoError(t, os.WriteFile(filepath.Join(dir, in), nil, 0o600))
		sl, err := initStorageLayer(config.AddDefaults(&config.Root{Torrent: &config.TorrentGlobal{MetadataFolder: dir}}))
		require.ErrorContains(t, err, want, in)
		require.Nil(t, sl.fis)
	}
}

// Without a fuse: or webdav: section neither starts, and the rest goes on.
func TestStartMounts_NothingConfigured(t *testing.T) {
	keepLogger(t)
	var out strings.Builder
	synctest.Test(t, func(t *testing.T) {
		log.Logger = zerolog.New(&out)
		startFUSEMount(nil, nil, "")
		startWebDAVMount(&config.Root{}, nil)
		synctest.Wait()
	})
	require.Contains(t, out.String(), "webDAV configuration not found")
}

func TestRuntimeStatsLogger(t *testing.T) {
	keepLogger(t)
	var out strings.Builder
	synctest.Test(t, func(t *testing.T) {
		log.Logger = zerolog.New(&out)
		done := make(chan struct{})
		go runtimeStatsLogger(done)
		time.Sleep(2*runtimeStatsInterval + time.Second)
		synctest.Wait()
		close(done) // a logger that went on would keep the test from ending
	})
	require.Equal(t, 2, strings.Count(out.String(), "runtime stats"))
}
