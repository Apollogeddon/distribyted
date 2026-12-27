package torrent

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/Apollogeddon/distribyted/internal/config"
	"github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/require"
)

func TestServer_StartAndWatch(t *testing.T) {
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = t.TempDir()
	cfg.ListenPort = 0
	cfg.NoDHT = true
	cfg.NoDefaultPortForwarding = true
	cfg.DisableIPv6 = true
	cfg.DisableUTP = true

	client, err := torrent.NewClient(cfg)
	require.NoError(t, err)
	defer client.Close()

	pc := storage.NewMapPieceCompletion()

	serverFolder := t.TempDir()

	// create a dummy file
	dummyFile := filepath.Join(serverFolder, "dummy.txt")
	err = os.WriteFile(dummyFile, []byte("hello world"), 0o644)
	require.NoError(t, err)

	serverCfg := &config.Server{
		Name:            "test-server",
		Path:            serverFolder,
		WatcherInterval: 1,
	}

	srv := NewServer(client, pc, serverCfg)

	err = srv.Start()
	require.NoError(t, err)
	defer func() { _ = srv.Close() }()

	changedFrom := func(magnet string) {
		t.Helper()
		require.Eventually(t, func() bool {
			i := srv.Info()
			return i.Magnet != magnet && i.State == SEEDING.String()
		}, 20*time.Second, 10*time.Millisecond, "the magnet should follow what's in the folder")
	}
	changedFrom("")

	info := srv.Info()
	firstMagnet := info.Magnet
	require.Equal(t, "test-server", info.Name)
	require.Equal(t, serverFolder, info.Folder)
	require.NotEmpty(t, firstMagnet)
	require.Equal(t, SEEDING.String(), info.State)

	// test fsnotify by adding a new file
	dummyFile2 := filepath.Join(serverFolder, "dummy2.txt")
	err = os.WriteFile(dummyFile2, []byte("hello world 2"), 0o644)
	require.NoError(t, err)

	changedFrom(firstMagnet)
	// the torrent for the old contents is dropped, not left seeding beside the new one
	require.Len(t, client.Torrents(), 1)

	// a folder created after start is watched too: a file written inside it changes the
	// magnet again
	sub := filepath.Join(serverFolder, "later")
	require.NoError(t, os.Mkdir(sub, 0o755))
	require.Eventually(t, func() bool { return slices.Contains(srv.fw.WatchList(), sub) }, 20*time.Second, 10*time.Millisecond)
	afterMkdir := srv.Info().Magnet
	require.NoError(t, os.WriteFile(filepath.Join(sub, "inside.txt"), []byte("inside"), 0o644))
	changedFrom(afterMkdir)
	require.Len(t, client.Torrents(), 1)
}

func TestServer_Trackers(t *testing.T) {
	srv := &Server{cfg: &config.Server{Trackers: []string{"udp://tracker.com:80"}}}
	require.Equal(t, []string{"udp://tracker.com:80"}, srv.trackers())
}

func TestServer_CloseNil(t *testing.T) {
	srv := &Server{}
	require.NoError(t, srv.Close())
}

func TestServer_WalkFuncSkipsErrors(t *testing.T) {
	srv := NewServer(nil, nil, &config.Server{Name: "test-server"})

	w, err := fsnotify.NewWatcher()
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	walkFn := srv.watchFolderWalkFunc(w)

	// info is nil whenever err is set; this must not panic and must keep
	// scanning (return nil), not abort the whole walk.
	require.NotPanics(t, func() {
		err := walkFn("/nope", nil, errors.New("permission denied"))
		require.NoError(t, err)
	})
}

func TestServer_Start_UnreadableSubdir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits behave differently on windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores permission bits")
	}

	serverFolder := t.TempDir()

	readableFile := filepath.Join(serverFolder, "readable.txt")
	require.NoError(t, os.WriteFile(readableFile, []byte("hello"), 0o644))

	noAccessDir := filepath.Join(serverFolder, "noaccess")
	require.NoError(t, os.Mkdir(noAccessDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(noAccessDir, "hidden.txt"), []byte("secret"), 0o644))
	require.NoError(t, os.Chmod(noAccessDir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(noAccessDir, 0o755) })

	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = t.TempDir()
	cfg.ListenPort = 0
	cfg.NoDHT = true
	cfg.NoDefaultPortForwarding = true
	cfg.DisableIPv6 = true
	cfg.DisableUTP = true

	client, err := torrent.NewClient(cfg)
	require.NoError(t, err)
	defer client.Close()

	pc := storage.NewMapPieceCompletion()

	srv := NewServer(client, pc, &config.Server{Name: "test-server", Path: serverFolder})

	// This is the exact bug: filepath.Walk passes a nil info alongside a
	// non-nil err for the unreadable subdir, and the old code called
	// info.Mode() before checking err, panicking here and never returning
	// from Start(). Magnet generation itself still fails separately (the
	// third-party BuildFromFilePath can't read the subdir either), which is
	// expected and not what this test is about.
	require.NoError(t, srv.Start())
	defer func() { _ = srv.Close() }()

	require.Eventually(t, func() bool {
		return srv.Info().State != ""
	}, 5*time.Second, 100*time.Millisecond, "server should reach a terminal state without crashing")
}

func TestServer_Start_InvalidPath(t *testing.T) {
	// Create a file and try to use it as a base directory to guarantee MkdirAll fails
	dummyFile := filepath.Join(t.TempDir(), "dummy")
	require.NoError(t, os.WriteFile(dummyFile, []byte("test"), 0o644))
	invalidPath := filepath.Join(dummyFile, "nested")

	srv := NewServer(nil, nil, &config.Server{Path: invalidPath})
	err := srv.Start()
	require.Error(t, err)
}

// A folder back to contents whose torrent was waiting to be dropped keeps it, and a torrent
// dropped as it was added is added again rather than left seeding nothing.
func TestServer_MakeMagnet_KeepsATorrentDroppedAsItWasAdded(t *testing.T) {
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = t.TempDir()
	cfg.ListenPort = 0
	cfg.NoDHT = true
	cfg.NoDefaultPortForwarding = true
	cfg.DisableIPv6 = true
	cfg.DisableUTP = true
	client, err := torrent.NewClient(cfg)
	require.NoError(t, err)
	defer client.Close()

	folder := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(folder, "a.txt"), []byte("contents"), 0o644))
	srv := NewServer(client, storage.NewMapPieceCompletion(), &config.Server{Name: "s", Path: folder})

	var kept []string
	keepTorrent = func(hash string) {
		kept = append(kept, hash)
		// the drop a read in flight deferred runs as the torrent is added again
		if to, ok := client.Torrent(metainfo.NewHashFromHex(hash)); ok {
			to.Drop()
		}
	}
	t.Cleanup(func() { keepTorrent = fs.KeepTorrent })

	require.NoError(t, srv.makeMagnet())
	require.Len(t, kept, 1)
	srv.mu.RLock()
	to := srv.t
	srv.mu.RUnlock()
	require.False(t, isClosed(TorrentWrapper{to}), "the server seeds a torrent the client dropped")
	got, ok := client.Torrent(to.InfoHash())
	require.True(t, ok)
	require.Same(t, to, got)
	require.Equal(t, kept[0], to.InfoHash().HexString())
}
