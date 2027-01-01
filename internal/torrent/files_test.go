package torrent

import (
	"maps"
	"slices"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	atorrent "github.com/anacrolix/torrent"

	"github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/Apollogeddon/distribyted/internal/testport"
	"github.com/Apollogeddon/distribyted/internal/torrent/loader"
)

// packClient is a real client without a network, and the magnet of a pack of three episodes
// whose metadata db has.
func packClient(t *testing.T, db loader.LoaderAdder) (c TorrentClient, magnet, hash string) {
	t.Helper()
	client, err := testport.Listen(func(port int) (*atorrent.Client, error) {
		cfg := atorrent.TestingConfig(t)
		cfg.ListenPort = port
		return atorrent.NewClient(cfg)
	})
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })

	info := metainfo.Info{Name: "Pack", PieceLength: 16384, Pieces: make([]byte, 20)}
	for _, n := range []string{"E1.mkv", "E2.mkv", "E3.mkv"} {
		info.Files = append(info.Files, metainfo.FileInfo{Path: []string{"S1", n}, Length: 10})
	}
	b, err := bencode.Marshal(info)
	require.NoError(t, err)
	mi := metainfo.MetaInfo{InfoBytes: b}
	hash = mi.HashInfoBytes().HexString()
	require.NoError(t, db.SaveInfo(hash, b))
	return ClientWrapper{client}, "magnet:?xt=urn:btih:" + hash, hash
}

func TestService_ListFiles(t *testing.T) {
	db, err := loader.NewDB("")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	c, magnet, hash := packClient(t, db)

	start := func() *Service {
		s := NewService([]loader.Loader{db}, db, NewStats(), c, 1, 1, true, false, nil)
		require.NoError(t, s.AddMagnet("tv", magnet))
		return s
	}
	listed := func(s *Service, route string) []string {
		files, err := s.fss["/"+route].ReadDir("/Pack/S1")
		require.NoError(t, err)
		return slices.Sorted(maps.Keys(files))
	}

	s := start()
	require.Equal(t, []string{"E1.mkv", "E2.mkv", "E3.mkv"}, listed(s, "tv"))
	require.True(t, s.s.Brief()[0].Settling)
	require.NoError(t, s.ListFiles(hash, []int{0, 1, 2}, false))
	require.False(t, s.s.Brief()[0].Settling, "they're chosen")
	require.NoError(t, s.ListFiles(hash, []int{1}, true))
	require.Equal(t, []string{"E2.mkv"}, listed(s, "tv"))
	changed, err := s.listFiles(hash, []int{1}, true)
	require.NoError(t, err)
	require.False(t, changed, "sent again, it stops nothing that's being saved")
	files, err := s.Files(hash)
	require.NoError(t, err)
	require.Equal(t, []TorrentFile{{"Pack/S1/E1.mkv", 10, false}, {"Pack/S1/E2.mkv", 10, true}, {"Pack/S1/E3.mkv", 10, false}}, files)

	// links are made again from the path of what they show
	f, err := s.fss["/tv"].Open("/Pack/S1/E1.mkv")
	require.NoError(t, err)
	require.NotNil(t, f)

	s = start()
	require.Equal(t, []string{"E2.mkv"}, listed(s, "tv"), "the same after a restart")
	require.NoError(t, s.AddMagnet("other", magnet))
	require.Equal(t, []string{"E2.mkv"}, listed(s, "other"), "and in another route")

	require.ErrorIs(t, s.ListFiles(hash, []int{3}, true), ErrNoSuchFile)
	require.ErrorIs(t, s.ListFiles("e3b0c44298fc1c149afbf4c8996fb92427ae41e4", []int{0}, true), ErrTorrentNotFound)

	require.NoError(t, s.RemoveFromHash("tv", hash))
	require.NoError(t, s.RemoveFromHash("other", hash))
	unlisted, err := db.LoadUnlisted(hash)
	require.NoError(t, err)
	require.Empty(t, unlisted, "forgotten with the torrent")
}

func TestService_FilesBeforeMetadata(t *testing.T) {
	tor := &mockTorrent{gotInfo: make(chan struct{})}
	c := &mockTorrentClient{torrentFunc: func(metainfo.Hash) (fs.Torrent, bool) { return tor, true }}
	s := NewService(nil, &MockLoaderAdder{}, NewStats(), c, 1, 1, true, false, nil)
	files, err := s.Files("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	require.NoError(t, err)
	require.Empty(t, files)
	require.ErrorIs(t, s.ListFiles("e3b0c44298fc1c149afbf4c8996fb92427ae41e4", []int{0}, false), ErrNoMetadata)
}
