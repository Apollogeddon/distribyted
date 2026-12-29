package torrent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/Apollogeddon/distribyted/internal/torrent/loader"
)

const removeHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4"

const removeMagnet = "magnet:?xt=urn:btih:" + removeHash

// removeFixture is a service over a real store, whose client has one torrent without its
// metadata, as one nobody shares.
type removeFixture struct {
	db      *loader.DB
	t       *mockTorrent
	svc     *Service
	stats   *Stats
	removed []string
	refuses error // what the client says to a magnet, if it doesn't take it
}

func newRemoveFixture(t *testing.T, addTimeout int, loaders ...loader.Loader) *removeFixture {
	t.Helper()
	db, err := loader.NewDB("")
	require.NoError(t, err)
	f := &removeFixture{db: db, stats: NewStats(), t: &mockTorrent{hash: metainfo.NewHashFromHex(removeHash), gotInfo: make(chan struct{})}}
	client := &mockTorrentClient{
		addMagnetFunc:          func(string) (fs.Torrent, error) { return f.t, f.refuses },
		addTorrentFromFileFunc: func(string) (fs.Torrent, error) { return f.t, nil },
		torrentFunc:            func(metainfo.Hash) (fs.Torrent, bool) { return f.t, true },
	}
	f.svc = NewService(loaders, db, f.stats, client, addTimeout, 1, false, false, nil)
	f.svc.OnTorrentRemoved(func(h string) { f.removed = append(f.removed, h) })
	t.Cleanup(func() {
		f.svc.cancel()
		f.svc.loadWg.Wait()
		_ = db.Close()
	})
	return f
}

func (f *removeFixture) requireGone(t *testing.T) {
	t.Helper()
	stored, err := f.db.ListMagnets()
	require.NoError(t, err)
	require.Empty(t, stored, "it would come back at the next start")
	require.Empty(t, f.stats.GetRoutesFromHash(removeHash))
}

func TestRemove_StillLoading(t *testing.T) {
	for name, remove := range map[string]func(*Service) error{
		"by hash":  func(s *Service) error { return s.RemoveFromHashOnly(removeHash) },
		"by route": func(s *Service) error { return s.RemoveFromHash("films", removeHash) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRemoveFixture(t, 60)
			require.NoError(t, f.db.AddMagnet("films", removeMagnet))
			_, err := f.svc.Load()
			require.NoError(t, err)
			require.NoError(t, remove(f.svc))

			close(f.t.gotInfo)
			f.svc.loadWg.Wait()
			f.requireGone(t)
			require.Positive(t, f.t.drops, "the client stops looking for it")
			require.Equal(t, LoadProgress{Total: 1}, f.svc.Loading(), "removed isn't failed")
			require.Equal(t, []string{removeHash}, f.removed)
		})
	}
}

func TestRemove_DidNotLoad(t *testing.T) {
	for name, tc := range map[string]struct {
		refuses error
		failed  int
	}{
		"the client refused it": {errors.New("no"), 1},
		"no metadata in time":   {nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRemoveFixture(t, 0)
			f.refuses = tc.refuses
			require.NoError(t, f.db.AddMagnet("films", removeMagnet))
			require.NoError(t, f.db.AddMagnet("shows", removeMagnet))
			_, err := f.svc.Load()
			require.NoError(t, err)
			f.svc.loadWg.Wait()
			require.Equal(t, tc.failed, f.svc.Loading().Failed)

			require.NoError(t, f.svc.RemoveFromHashOnly(removeHash), "from every route it's stored in")
			f.requireGone(t)
			require.Zero(t, f.svc.Loading().Failed)
			require.ErrorIs(t, f.svc.RemoveFromHashOnly(removeHash), ErrTorrentNotFound)
		})
	}
}

// Removing it by its hash is for good, however many folders it's in.
func TestRemove_LoadedInTwoRoutes(t *testing.T) {
	f := newRemoveFixture(t, 60)
	close(f.t.gotInfo)
	require.NoError(t, f.svc.AddMagnet("films", removeMagnet))
	require.NoError(t, f.svc.AddMagnet("shows", removeMagnet))
	require.Len(t, f.stats.GetRoutesFromHash(removeHash), 2)

	require.NoError(t, f.svc.RemoveFromHashOnly(removeHash))
	f.requireGone(t)
	require.Equal(t, 1, f.t.drops)
	require.Equal(t, []string{removeHash}, f.removed)
	require.ErrorIs(t, f.svc.RemoveFromHashOnly(removeHash), ErrTorrentNotFound)
}

// One being added isn't stored yet, and mustn't be once it's removed.
func TestRemove_WhileBeingAdded(t *testing.T) {
	f := newRemoveFixture(t, 60)
	added := make(chan error, 1)
	go func() { added <- f.svc.AddMagnet("films", removeMagnet) }()
	require.Eventually(t, func() bool {
		return !errors.Is(f.svc.RemoveFromHashOnly(removeHash), ErrTorrentNotFound)
	}, 5*time.Second, time.Millisecond)
	close(f.t.gotInfo)
	require.Error(t, <-added)
	f.requireGone(t)

	require.NoError(t, f.svc.AddMagnet("films", removeMagnet), "it can be added again")
	require.Equal(t, []string{"films"}, f.stats.GetRoutesFromHash(removeHash))
}

// Another route still loading the torrent keeps it.
func TestRemove_OneRouteOfTwoLoading(t *testing.T) {
	f := newRemoveFixture(t, 60)
	require.NoError(t, f.db.AddMagnet("films", removeMagnet))
	require.NoError(t, f.db.AddMagnet("shows", removeMagnet))
	_, err := f.svc.Load()
	require.NoError(t, err)
	require.NoError(t, f.svc.RemoveFromHash("films", removeHash))
	close(f.t.gotInfo)
	f.svc.loadWg.Wait()
	require.Equal(t, []string{"shows"}, f.stats.GetRoutesFromHash(removeHash))
	require.Zero(t, f.t.drops)
	require.Empty(t, f.removed)
}

// The configuration file and watched folders aren't distribyted's to change.
func TestRemove_FromConfigStays(t *testing.T) {
	mi := &metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(metainfo.Info{Name: "Film", PieceLength: 1 << 20, Length: 1, Pieces: make([]byte, 20)})}
	p := filepath.Join(t.TempDir(), "film.torrent")
	file, err := os.Create(p)
	require.NoError(t, err)
	require.NoError(t, mi.Write(file))
	require.NoError(t, file.Close())
	fileHash := mi.HashInfoBytes()

	for name, c := range map[string]struct {
		l    *MockLoader
		hash string
	}{
		"magnet": {&MockLoader{Magnets: map[string][]string{"films": {removeMagnet}}}, removeHash},
		"folder": {&MockLoader{TorrentPaths: map[string][]string{"films": {p}}}, fileHash.HexString()},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRemoveFixture(t, 60, c.l)
			f.t.hash = metainfo.NewHashFromHex(c.hash)
			_, err := f.svc.Load()
			require.NoError(t, err)
			require.ErrorIs(t, f.svc.RemoveFromHashOnly(c.hash), ErrTorrentNotFound, "nothing of it to remove yet")
			require.Error(t, f.svc.RemoveFromHash("films", c.hash))

			close(f.t.gotInfo)
			f.svc.loadWg.Wait()
			require.Equal(t, []string{"films"}, f.stats.GetRoutesFromHash(c.hash))
			err = f.svc.RemoveFromHashOnly(c.hash)
			require.ErrorContains(t, err, "cannot be removed")
			require.NotErrorIs(t, err, ErrTorrentNotFound)
			require.True(t, strings.Contains(err.Error(), c.hash))
		})
	}
}
