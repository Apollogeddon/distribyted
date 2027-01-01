package torrent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/config"
)

// sendingTorrent knows whether it may send to others.
type sendingTorrent struct {
	*mockTorrent
	quiet bool
}

func (t *sendingTorrent) AllowDataUpload()    { t.quiet = false }
func (t *sendingTorrent) DisallowDataUpload() { t.quiet = true }

func TestService_Pause(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paused.json")
	var one, two, three *sendingTorrent
	start := func() *Service {
		s := NewService(nil, &MockLoaderAdder{}, NewStats(), nil, 1, 1, false, false, NewTimings())
		t.Cleanup(s.cancel)
		require.NoError(t, s.KeepPauses(path))
		for n, into := range map[byte]**sendingTorrent{1: &one, 2: &two} {
			*into = &sendingTorrent{mockTorrent: &mockTorrent{hash: metainfo.Hash{n}}}
			s.s.Add("films", *into)
		}
		three = &sendingTorrent{mockTorrent: &mockTorrent{hash: metainfo.Hash{3}}}
		return s
	}
	s := start()
	h1, h2, h3 := one.hash.HexString(), two.hash.HexString(), three.hash.HexString()
	paused := func() []bool { return []bool{s.s.Paused(h1), s.s.Paused(h2), s.s.Paused(h3)} }

	require.NoError(t, s.Pause([]string{h1, h3}))
	require.Equal(t, []bool{true, false, false}, paused(), "only those that are here")
	require.Equal(t, []bool{true, false}, []bool{one.quiet, two.quiet})
	s = start()
	require.Equal(t, []bool{true, false, false}, paused(), "over a restart")

	require.NoError(t, s.Pause([]string{"all"}))
	require.Equal(t, []bool{true, true, true}, paused(), "those to come too")
	require.True(t, s.s.AllPaused())
	require.NoError(t, s.Resume([]string{h3}))
	require.True(t, s.s.AllPaused(), "one that isn't here")
	require.NoError(t, s.Resume([]string{h1}))
	require.Equal(t, []bool{false, true, false}, paused())
	require.False(t, one.quiet)
	s.forgetPause(h2)
	require.Equal(t, []bool{false, false, false}, paused())
	require.NoError(t, s.Pause([]string{"all"}))
	require.NoError(t, s.Resume([]string{"all"}))
	require.Equal(t, []bool{false, false, false}, paused())

	// it can't be saved
	s.s.pauses.path = filepath.Join(path, "x")
	require.Error(t, s.Pause([]string{"all"}))
	require.Equal(t, []bool{false, false, false}, paused())

	require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
	require.Error(t, s.KeepPauses(path))
	require.Equal(t, []bool{false, false, false}, paused())
}

func TestKeepLimits(t *testing.T) {
	// as it was before there were settings for them
	require.Equal(t, KeepLimits{AtOnce: 3, SpaceLeft: 1 << 30}, KeepLimitsOf(config.AddDefaults(&config.Root{}).Torrent))
	require.Equal(t, int64(512<<20), defaultKeepLimits().floor())
	require.Equal(t, KeepLimits{AtOnce: 1, StreamsFirst: true}, KeepLimitsOf(&config.TorrentGlobal{SaveAtOnce: 1, SaveSpaceLeft: -1, StreamsFirst: true}))
	require.Equal(t, int64(50<<20), KeepLimits{SpaceLeft: 100 << 20}.floor())
	require.Equal(t, int64(9728<<20), KeepLimits{SpaceLeft: 10 << 30}.floor())
}

// Those still being added when one of them goes on stay paused, and can be paused themselves.
func TestService_PauseWhileLoading(t *testing.T) {
	s := NewService(nil, &MockLoaderAdder{}, NewStats(), nil, 1, 1, false, false, NewTimings())
	t.Cleanup(s.cancel)
	one, two := metainfo.Hash{1}, metainfo.Hash{2}
	s.s.Add("films", &mockTorrent{hash: one})
	s.startAdd(two.HexString(), "films", true)
	require.NoError(t, s.Pause([]string{"all"}))
	require.NoError(t, s.Resume([]string{one.HexString()}))
	require.False(t, s.s.Paused(one.HexString()))
	require.True(t, s.s.Paused(two.HexString()))
	require.NoError(t, s.Resume([]string{two.HexString()}))
	require.NoError(t, s.Pause([]string{two.HexString()}))
	require.True(t, s.s.Paused(two.HexString()))
}

// A folder shared as a torrent is in no route, and is sent to nobody either while everything is paused.
func TestService_PausesSharedFolders(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.bin"), make([]byte, 1<<20), 0o600))
	client := func(seed bool) *torrent.Client {
		c := torrent.NewDefaultClientConfig()
		c.Seed, c.NoDHT, c.DisableTrackers, c.NoDefaultPortForwarding, c.ListenPort, c.DataDir = seed, true, true, true, 0, t.TempDir()
		cl, err := torrent.NewClient(c)
		require.NoError(t, err)
		t.Cleanup(func() { cl.Close() })
		return cl
	}
	from, to := client(true), client(false)
	s := NewService(nil, &MockLoaderAdder{}, NewStats(), nil, 1, 1, false, false, NewTimings())
	t.Cleanup(s.cancel)
	require.NoError(t, s.KeepPauses(filepath.Join(t.TempDir(), "paused.json")))
	require.NoError(t, s.Pause([]string{"all"}))

	srv := NewServer(from, storage.NewMapPieceCompletion(), &config.Server{Name: "shared", Path: dir})
	s.PauseWith([]*Server{srv})
	require.NoError(t, srv.Start())
	t.Cleanup(func() { _ = srv.Close() })
	require.Eventually(t, func() bool { return srv.Info().State == SEEDING.String() }, 10*time.Second, 10*time.Millisecond)
	got, err := to.AddMagnet(srv.Info().Magnet)
	require.NoError(t, err)
	got.AddClientPeer(from)
	require.Never(t, func() bool { return got.BytesCompleted() > 0 }, time.Second, 20*time.Millisecond)

	require.NoError(t, s.Resume([]string{"all"}))
	got.AddClientPeer(from)
	select {
	case <-got.GotInfo():
	case <-time.After(20 * time.Second):
		t.Fatal("it isn't sent once it goes on")
	}
	got.DownloadAll()
	require.Eventually(t, func() bool { return got.BytesMissing() == 0 }, 20*time.Second, 20*time.Millisecond)
	require.NoError(t, s.Pause([]string{"all"}))
	require.True(t, srv.paused)
}
