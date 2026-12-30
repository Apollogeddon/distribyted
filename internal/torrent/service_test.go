package torrent

import (
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/chansync"
	"github.com/anacrolix/chansync/events"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/Apollogeddon/distribyted/internal/torrent/loader"
)

type MockLoader struct {
	Magnets      map[string][]string
	TorrentPaths map[string][]string
}

func (m *MockLoader) ListMagnets() (map[string][]string, error) {
	return m.Magnets, nil
}

func (m *MockLoader) ListTorrentPaths() (map[string][]string, error) {
	return m.TorrentPaths, nil
}

type MockLoaderAdder struct {
	MockLoader
	mu           sync.Mutex
	Links        map[string]string
	AddedMagnets map[string]string
	Infos        map[string][]byte
	Peers        map[string][]string
	Unlisted     map[string][]string
	Added        map[string]time.Time
	Kept         map[string][]byte
}

func (m *MockLoaderAdder) SaveKeep(hash string, record []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Kept == nil {
		m.Kept = make(map[string][]byte)
	}
	m.Kept[hash] = record
	return nil
}

func (m *MockLoaderAdder) ListKeeps() (map[string][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.Kept), nil
}

func (m *MockLoaderAdder) ForgetKeep(hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.Kept, hash)
	return nil
}

func (m *MockLoaderAdder) SaveAdded(hash string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Added == nil {
		m.Added = make(map[string]time.Time)
	}
	m.Added[hash] = at
	return nil
}

func (m *MockLoaderAdder) ListAdded() (map[string]time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.Added), nil
}

func (m *MockLoaderAdder) ForgetAdded(hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.Added, hash)
	return nil
}

func (m *MockLoaderAdder) SavePeers(hash string, addrs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Peers == nil {
		m.Peers = make(map[string][]string)
	}
	m.Peers[hash] = addrs
	return nil
}

func (m *MockLoaderAdder) LoadPeers(hash string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Peers[hash]
}

func (m *MockLoaderAdder) ForgetPeers(hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.Peers, hash)
	return nil
}

func (m *MockLoaderAdder) SaveUnlisted(hash string, paths []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Unlisted == nil {
		m.Unlisted = make(map[string][]string)
	}
	m.Unlisted[hash] = paths
	return nil
}

func (m *MockLoaderAdder) LoadUnlisted(hash string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Unlisted[hash], nil
}

func (m *MockLoaderAdder) ForgetUnlisted(hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.Unlisted, hash)
	return nil
}

func (m *MockLoaderAdder) SaveInfo(hash string, info []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Infos == nil {
		m.Infos = make(map[string][]byte)
	}
	m.Infos[hash] = info
	return nil
}

func (m *MockLoaderAdder) LoadInfo(hash string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	info, ok := m.Infos[hash]
	return info, ok
}

func (m *MockLoaderAdder) SavedHashes() ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var hashes []string
	for h := range m.Infos {
		hashes = append(hashes, h)
	}
	for h := range m.Peers {
		if _, ok := m.Infos[h]; !ok {
			hashes = append(hashes, h)
		}
	}
	return hashes, nil
}

func (m *MockLoaderAdder) ForgetInfo(hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.Infos, hash)
	return nil
}

func (m *MockLoaderAdder) AddMagnet(r, magnet string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.AddedMagnets == nil {
		m.AddedMagnets = make(map[string]string)
	}
	m.AddedMagnets[r] = magnet
	return nil
}

func (m *MockLoaderAdder) RoutesOf(h string) ([]string, error) {
	var routes []string
	for r, ms := range m.Magnets {
		for _, magnet := range ms {
			if strings.Contains(magnet, h) {
				routes = append(routes, r)
			}
		}
	}
	return routes, nil
}

func (m *MockLoaderAdder) ListLinks() (map[string]string, error) {
	return m.Links, nil
}

func (m *MockLoaderAdder) GetLink(newpath string) (string, bool, error) {
	v, ok := m.Links[strings.TrimPrefix(newpath, "/")]
	return v, ok, nil
}

func (m *MockLoaderAdder) AddLink(oldpath, newpath string) error {
	return nil
}

func (m *MockLoaderAdder) RemoveLink(path string) error {
	return nil
}

func (m *MockLoaderAdder) RemoveFromHash(r, h string) (bool, error) {
	return true, nil
}

func TestService_Load_Full(t *testing.T) {
	stats := NewStats()
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	magnet := "magnet:?xt=urn:btih:e3b0c44298fc1c149afbf4c8996fb92427ae41e4"

	mockT := &mockTorrent{
		hash:    hash,
		gotInfo: make(chan struct{}),
	}
	close(mockT.gotInfo)

	mockC := &mockTorrentClient{
		addMagnetFunc: func(s string) (fs.Torrent, error) {
			return mockT, nil
		},
	}

	ml := &MockLoaderAdder{
		MockLoader: MockLoader{
			Magnets: map[string][]string{"r1": {magnet}},
		},
		Links: map[string]string{"o1": "n1"},
	}

	svc := NewService(nil, ml, stats, mockC, 1, 1, true, false, nil)

	fss, err := svc.Load()
	require.NoError(t, err)
	require.Contains(t, fss, "/r1")
}

// TestService_Load_ReturnsSnapshot guards against a data race (BACKLOG.md,
// Medium: "Service.Load() returns a map still being mutated"): Load() used
// to return the live s.fss map itself. addRoute — called both from
// background goroutines Load() spawns and from any later route
// registration — keeps writing to that same map indefinitely, but the
// caller (main.go) ranges the returned map with no access to Service's
// internal mutex at all. Every route known at Load() time is (today)
// inserted synchronously before it returns, so this wasn't an active crash,
// but it was a foot-gun: any future write path added to the live map would
// become a real concurrent-map crash with no warning. Load() must return
// an independent copy that later route additions can't reach.
func TestService_Load_ReturnsSnapshot(t *testing.T) {
	stats := NewStats()
	ml := &MockLoaderAdder{
		MockLoader: MockLoader{
			Magnets: map[string][]string{"r1": {}},
		},
	}
	svc := NewService(nil, ml, stats, nil, 1, 1, true, false, nil)

	fss, err := svc.Load()
	require.NoError(t, err)
	require.Contains(t, fss, "/r1")

	svc.addRoute("r2")

	require.NotContains(t, fss, "/r2", "the map returned by Load() must not observe routes added afterward")
}

func TestService_Load(t *testing.T) {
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

	stats := NewStats()

	l1 := &MockLoader{
		Magnets: map[string][]string{
			"route1": {"magnet:?xt=urn:btih:e3b0c44298fc1c149afbf4c8996fb92427ae41e4"},
		},
	}

	db := &MockLoaderAdder{
		MockLoader: MockLoader{
			Magnets: map[string][]string{
				"route2": {"magnet:?xt=urn:btih:3b5b68df56502da2f1fb89eb5b3cba14d3345c2f"},
			},
		},
	}

	svc := NewService([]loader.Loader{l1}, db, stats, &ClientWrapper{client}, 1, 1, true, false, nil)

	fss, err := svc.Load()
	require.NoError(t, err)

	require.Contains(t, fss, "/route1")
	require.Contains(t, fss, "/route2")

	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return len(svc.fss) == 2
	}, 5*time.Second, 100*time.Millisecond, "expected 2 filesystems after add timeout")
}

func TestService_addTorrent_Timeout(t *testing.T) {
	stats := NewStats()
	gotInfo := make(chan struct{})
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")

	mockT := &mockTorrent{
		hash:    hash,
		gotInfo: gotInfo,
	}

	mockC := &mockTorrentClient{
		addMagnetFunc: func(s string) (fs.Torrent, error) {
			return mockT, nil
		},
	}

	svc := NewService(nil, &MockLoaderAdder{}, stats, mockC, 1, 1, true, false, nil)

	// This should not return error even if it timeouts
	err := svc.AddMagnet("test", "magnet:?xt=urn:btih:e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	require.NoError(t, err)
}

func TestService_RemoveFromHash(t *testing.T) {
	stats := NewStats()
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")

	mockT := &mockTorrent{
		hash:    hash,
		name:    "test",
		gotInfo: make(chan struct{}),
	}
	close(mockT.gotInfo)

	mockC := &mockTorrentClient{
		torrentFunc: func(h metainfo.Hash) (fs.Torrent, bool) {
			if h == hash {
				return mockT, true
			}
			return nil, false
		},
		addMagnetFunc: func(s string) (fs.Torrent, error) {
			return mockT, nil
		},
	}

	db := &MockLoaderAdder{}
	svc := NewService(nil, db, stats, mockC, 1, 1, true, false, nil)

	err := svc.AddMagnet("route1", "magnet:?xt=urn:btih:e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	require.NoError(t, err)

	err = svc.RemoveFromHash("route1", hash.HexString())
	require.NoError(t, err)
}

func TestService_Listeners(t *testing.T) {
	stats := NewStats()
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")

	mockT := &mockTorrent{
		hash:    hash,
		gotInfo: make(chan struct{}),
	}
	close(mockT.gotInfo)

	mockC := &mockTorrentClient{
		addMagnetFunc: func(s string) (fs.Torrent, error) {
			return mockT, nil
		},
		torrentFunc: func(h metainfo.Hash) (fs.Torrent, bool) {
			return mockT, true
		},
	}

	svc := NewService(nil, &MockLoaderAdder{}, stats, mockC, 1, 1, true, false, nil)

	routeAddedCalled := false
	svc.OnRouteAdded(func(r string, f fs.Filesystem) {
		routeAddedCalled = true
	})

	torrentRemovedCalled := false
	svc.OnTorrentRemoved(func(h string) {
		torrentRemovedCalled = true
	})

	err := svc.AddMagnet("route1", "magnet:?xt=urn:btih:e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	require.NoError(t, err)
	require.True(t, routeAddedCalled)

	err = svc.RemoveFromHash("route1", hash.HexString())
	require.NoError(t, err)
	require.True(t, torrentRemovedCalled)
}

// TestService_AddRoute_ListenerReentry guards against a deadlock: addRoute
// used to fire routeAddedListeners while still holding s.mu. In production
// that listener calls ContainerFs.AddFS, crossing into a different mutex —
// but any listener that calls back into Service itself (e.g. registering
// another listener) would deadlock on s.mu if it were still held. Simulate
// that re-entry directly.
func TestService_AddRoute_ListenerReentry(t *testing.T) {
	stats := NewStats()
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")

	mockT := &mockTorrent{
		hash:    hash,
		gotInfo: make(chan struct{}),
	}
	close(mockT.gotInfo)

	mockC := &mockTorrentClient{
		addMagnetFunc: func(s string) (fs.Torrent, error) {
			return mockT, nil
		},
	}

	svc := NewService(nil, &MockLoaderAdder{}, stats, mockC, 1, 1, true, false, nil)

	svc.OnRouteAdded(func(r string, f fs.Filesystem) {
		svc.OnRouteAdded(func(string, fs.Filesystem) {}) // re-enters Service, would deadlock if s.mu were still held
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = svc.AddMagnet("route1", "magnet:?xt=urn:btih:e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("addRoute deadlocked when its listener re-entered Service")
	}
}

func TestService_AddLink(t *testing.T) {
	db := &MockLoaderAdder{}
	svc := NewService(nil, db, nil, nil, 1, 1, true, false, nil)

	err := svc.AddLink("old", "new")
	require.NoError(t, err)

	err = svc.RemoveLink("new")
	require.NoError(t, err)

	_, err = svc.ListLinks()
	require.NoError(t, err)
}

func TestService_PublicMethods(t *testing.T) {
	stats := NewStats()
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")

	mockT := &mockTorrent{hash: hash}
	mockC := &mockTorrentClient{
		torrentFunc: func(h metainfo.Hash) (fs.Torrent, bool) {
			return mockT, true
		},
		addTorrentFromFileFunc: func(path string) (fs.Torrent, error) {
			return mockT, nil
		},
	}

	svc := NewService(nil, &MockLoaderAdder{}, stats, mockC, 1, 1, true, false, nil)

	// Test AddTorrentFromFile
	err := svc.AddTorrentFromFile("r1", "p1")
	require.NoError(t, err)

	// Test Torrent
	tor, ok := svc.Torrent(hash.HexString())
	require.True(t, ok)
	require.Equal(t, mockT, tor)

	_, ok = svc.Torrent("invalid")
	require.False(t, ok)

	// Test Close
	svc.Close()
}

func TestService_LinkCallbacks(t *testing.T) {
	svc := NewService(nil, &MockLoaderAdder{}, nil, nil, 1, 1, true, false, nil)

	addedOld, addedNew := "", ""
	svc.OnLinkAdded(func(o, n string) {
		addedOld, addedNew = o, n
	})

	removedPath := ""
	svc.OnLinkRemoved(func(p string) {
		removedPath = p
	})

	_ = svc.AddLink("o", "n")
	require.Equal(t, "/o", addedOld)
	require.Equal(t, "/n", addedNew)

	_ = svc.RemoveLink("n")
	require.Equal(t, "/n", removedPath)
}

func TestService_RemoveFromHashOnly(t *testing.T) {
	stats := NewStats()
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")

	mockT := &mockTorrent{
		hash:    hash,
		gotInfo: make(chan struct{}),
	}
	close(mockT.gotInfo)

	mockC := &mockTorrentClient{
		addMagnetFunc: func(s string) (fs.Torrent, error) {
			return mockT, nil
		},
		torrentFunc: func(h metainfo.Hash) (fs.Torrent, bool) {
			return mockT, true
		},
	}

	svc := NewService(nil, &MockLoaderAdder{}, stats, mockC, 1, 1, true, false, nil)

	// Should fail if not added yet
	err := svc.RemoveFromHashOnly(hash.HexString())
	require.ErrorIs(t, err, ErrTorrentNotFound)

	_ = svc.AddMagnet("route1", "magnet:?xt=urn:btih:e3b0c44298fc1c149afbf4c8996fb92427ae41e4")

	err = svc.RemoveFromHashOnly(hash.HexString())
	require.NoError(t, err)
}

func TestService_addTorrent_TimeoutError(t *testing.T) {
	stats := NewStats()
	gotInfo := make(chan struct{}) // never closed — simulates a stalled torrent
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")

	mockT := &mockTorrent{
		hash:    hash,
		gotInfo: gotInfo,
	}

	mockC := &mockTorrentClient{
		addMagnetFunc: func(s string) (fs.Torrent, error) {
			return mockT, nil
		},
	}

	// continueWhenAddTimeout=false: must return an error when GotInfo never fires
	svc := NewService(nil, &MockLoaderAdder{}, stats, mockC, 1, 1, false, false, nil)
	defer svc.Close()

	err := svc.AddMagnet("test", "magnet:?xt=urn:btih:e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	require.Error(t, err)
	require.Contains(t, err.Error(), "timeout")
	// the failed torrent doesn't stay in the client fetching metadata forever
	require.Equal(t, 1, mockT.drops)
}

func TestService_logSwarmHealth_NoPanic(t *testing.T) {
	stats := NewStats()
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")

	mockT := &mockTorrent{
		hash:    hash,
		gotInfo: make(chan struct{}),
	}
	close(mockT.gotInfo)

	mockC := &mockTorrentClient{
		addMagnetFunc: func(s string) (fs.Torrent, error) {
			return mockT, nil
		},
	}

	svc := NewService(nil, &MockLoaderAdder{}, stats, mockC, 1, 1, true, false, nil)
	defer svc.Close()

	// Empty stats — should be a no-op without panic
	require.NotPanics(t, func() { svc.logSwarmHealth() })

	// Add a torrent and call again to exercise the logging path
	_ = svc.AddMagnet("route1", "magnet:?xt=urn:btih:e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	require.NotPanics(t, func() { svc.logSwarmHealth() })

	// Second call hits the deduplication path (same progress → no log)
	require.NotPanics(t, func() { svc.logSwarmHealth() })
}

func TestService_ConcurrentMagnetAdds(t *testing.T) {
	stats := NewStats()
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	magnet := "magnet:?xt=urn:btih:e3b0c44298fc1c149afbf4c8996fb92427ae41e4"

	mockT := &mockTorrent{
		hash:    hash,
		gotInfo: make(chan struct{}),
	}
	close(mockT.gotInfo)

	mockC := &mockTorrentClient{
		addMagnetFunc: func(s string) (fs.Torrent, error) {
			return mockT, nil
		},
		torrentFunc: func(h metainfo.Hash) (fs.Torrent, bool) {
			return mockT, true
		},
	}

	db := &MockLoaderAdder{}
	svc := NewService(nil, db, stats, mockC, 1, 1, true, false, nil)

	errCh := make(chan error, 100)
	for i := 0; i < 100; i++ {
		go func(idx int) {
			route := "route" // Add to same route
			if idx%2 == 0 {
				route = "route2" // Or multiple routes
			}
			errCh <- svc.AddMagnet(route, magnet)
		}(i)
	}

	for i := 0; i < 100; i++ {
		err := <-errCh
		require.NoError(t, err)
	}

	// Should have 2 routes in the DB
	require.Len(t, db.AddedMagnets, 2)
}

func TestService_RemoveFromHash_KeepsOtherRoutes(t *testing.T) {
	stats := NewStats()
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	mockT := &mockTorrent{hash: hash, name: "test", gotInfo: make(chan struct{})}
	close(mockT.gotInfo)
	mockC := &mockTorrentClient{
		torrentFunc:   func(metainfo.Hash) (fs.Torrent, bool) { return mockT, true },
		addMagnetFunc: func(string) (fs.Torrent, error) { return mockT, nil },
	}
	svc := NewService(nil, &MockLoaderAdder{}, stats, mockC, 1, 1, true, false, nil)
	removed := 0
	svc.OnTorrentRemoved(func(string) { removed++ })

	const magnet = "magnet:?xt=urn:btih:e3b0c44298fc1c149afbf4c8996fb92427ae41e4"
	require.NoError(t, svc.AddMagnet("movies", magnet))
	require.NoError(t, svc.AddMagnet("tv", magnet))

	// removing it from one route leaves it running and listed in the other
	require.NoError(t, svc.RemoveFromHash("movies", hash.HexString()))
	require.Equal(t, 0, mockT.drops)
	require.Equal(t, 0, removed)
	require.Equal(t, []string{"tv"}, stats.GetRoutesFromHash(hash.HexString()))
	_, err := stats.Stats(hash.HexString())
	require.NoError(t, err)

	// removing it from the last route drops it
	require.NoError(t, svc.RemoveFromHash("tv", hash.HexString()))
	require.Equal(t, 1, mockT.drops)
	require.Equal(t, 1, removed)
}

func TestService_AddTorrentMetaInfo(t *testing.T) {
	info := metainfo.Info{Name: "movie.mkv", PieceLength: 16384, Length: 1, Pieces: make([]byte, 20)}
	infoBytes, err := bencode.Marshal(info)
	require.NoError(t, err)
	mi := &metainfo.MetaInfo{InfoBytes: infoBytes}
	hash := mi.HashInfoBytes()

	mockT := &mockTorrent{hash: hash, name: "movie.mkv", gotInfo: make(chan struct{}), info: &info}
	close(mockT.gotInfo)
	mockC := &mockTorrentClient{addTorrentFunc: func(got *metainfo.MetaInfo) (fs.Torrent, error) {
		require.Equal(t, hash, got.HashInfoBytes())
		return mockT, nil
	}}
	db := &MockLoaderAdder{}
	svc := NewService(nil, db, NewStats(), mockC, 1, 1, true, false, nil)

	require.NoError(t, svc.AddTorrentMetaInfo("tv", mi))
	// persisted as the magnet the file describes, so it is added again on restart
	require.Contains(t, db.AddedMagnets["tv"], "xt=urn:btih:"+hash.HexString())

	require.Error(t, svc.AddTorrentMetaInfo("../links", mi))
}

// infoTorrent is a mockTorrent whose info dictionary is known, as a torrent.Torrent's is.
type infoTorrent struct {
	*mockTorrent
	infoBytes []byte
}

func (t infoTorrent) Metainfo() metainfo.MetaInfo {
	return metainfo.MetaInfo{InfoBytes: t.infoBytes}
}

// TestService_SavedInfo: a torrent's info is saved once it has it, the next add of its
// magnet starts from it, saved info that doesn't match is dropped for the magnet as it
// is, and removing the torrent from its last route forgets it.
func TestService_SavedInfo(t *testing.T) {
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	magnet := "magnet:?xt=urn:btih:" + hash.HexString()
	gotInfo := make(chan struct{})
	close(gotInfo)
	tor := infoTorrent{
		mockTorrent: &mockTorrent{hash: hash, name: "film", gotInfo: gotInfo, info: &metainfo.Info{Name: "film"}},
		infoBytes:   []byte("d4:name4:filme"),
	}

	var plain, withInfo [][]byte
	var mismatch bool
	c := &mockTorrentClient{
		addMagnetFunc: func(string) (fs.Torrent, error) {
			plain = append(plain, nil)
			return tor, nil
		},
		addMagnetWithInfoFunc: func(_ string, info []byte) (fs.Torrent, error) {
			if mismatch {
				return nil, errors.New("info doesn't match")
			}
			withInfo = append(withInfo, info)
			return tor, nil
		},
		torrentFunc: func(metainfo.Hash) (fs.Torrent, bool) { return tor, true },
	}
	db := &MockLoaderAdder{}

	svc := NewService(nil, db, NewStats(), c, 1, 1, false, false, nil)
	require.NoError(t, svc.AddMagnet("films", magnet))
	require.Len(t, plain, 1, "nothing saved yet: the magnet as it is")
	saved, ok := db.LoadInfo(hash.HexString())
	require.True(t, ok)
	require.Equal(t, tor.infoBytes, saved)

	// as on the next start
	svc = NewService(nil, db, NewStats(), c, 1, 1, false, false, nil)
	require.NoError(t, svc.AddMagnet("films", magnet))
	require.Equal(t, [][]byte{tor.infoBytes}, withInfo, "started from the saved info")
	require.Len(t, plain, 1)

	mismatch = true
	svc = NewService(nil, db, NewStats(), c, 1, 1, false, false, nil)
	require.NoError(t, svc.AddMagnet("films", magnet))
	require.Len(t, plain, 2, "saved info that doesn't match: the magnet as it is")
	// and its own info saved again once it has it
	_, ok = db.LoadInfo(hash.HexString())
	require.True(t, ok)

	require.NoError(t, svc.RemoveFromHash("films", hash.HexString()))
	_, ok = db.LoadInfo(hash.HexString())
	require.False(t, ok, "forgotten with the torrent")
}

// TestService_Load_ForgetsUnloadedInfo: on loading, the info saved for a torrent no
// longer in the configuration, a watched folder or the database is forgotten, unless a
// .torrent file couldn't be read, so which torrents are loaded isn't certain.
func TestService_Load_ForgetsUnloadedInfo(t *testing.T) {
	const kept, inDB, gone = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4", "c9e15763f722f23e98a29decdfae341b98d53056", "0123456789abcdef0123456789abcdef01234567"
	gotInfo := make(chan struct{})
	close(gotInfo)
	c := &mockTorrentClient{
		addMagnetFunc: func(m string) (fs.Torrent, error) {
			spec, err := metainfo.ParseMagnetUri(m)
			require.NoError(t, err)
			return &mockTorrent{hash: spec.InfoHash, gotInfo: gotInfo}, nil
		},
	}
	newDB := func() *MockLoaderAdder {
		db := &MockLoaderAdder{MockLoader: MockLoader{Magnets: map[string][]string{"films": {"magnet:?xt=urn:btih:" + inDB}}}}
		for _, h := range []string{kept, inDB, gone} {
			require.NoError(t, db.SaveInfo(h, []byte("d4:name4:filme")))
			require.NoError(t, db.SavePeers(h, []string{"1.2.3.4:6881"}))
		}
		return db
	}
	config := &MockLoader{Magnets: map[string][]string{"films": {"magnet:?xt=urn:btih:" + kept}}}

	db := newDB()
	svc := NewService([]loader.Loader{config}, db, NewStats(), c, 1, 1, true, false, nil)
	_, err := svc.Load()
	require.NoError(t, err)
	svc.loadWg.Wait()
	saved, err := db.SavedHashes()
	require.NoError(t, err)
	require.ElementsMatch(t, []string{kept, inDB}, saved)
	require.Empty(t, db.LoadPeers(gone), "its peers forgotten too")
	require.NotEmpty(t, db.LoadPeers(kept))

	db = newDB()
	folder := &MockLoader{TorrentPaths: map[string][]string{"films": {filepath.Join(t.TempDir(), "unreadable.torrent")}}}
	c.addTorrentFromFileFunc = func(string) (fs.Torrent, error) { return nil, errors.New("unreadable") }
	svc = NewService([]loader.Loader{config, folder}, db, NewStats(), c, 1, 1, true, false, nil)
	_, err = svc.Load()
	require.NoError(t, err)
	svc.loadWg.Wait()
	saved, err = db.SavedHashes()
	require.NoError(t, err)
	require.Len(t, saved, 3, "nothing forgotten while a .torrent file can't be read")
}

// closedTorrent is a torrent the client dropped as it was being added again.
type closedTorrent struct {
	*mockTorrent
	closed chansync.SetOnce
}

func (c *closedTorrent) Closed() events.Done { return c.closed.Done() }

func TestService_AddMagnet_AddsAgainATorrentDroppedAsItWasAdded(t *testing.T) {
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	magnet := "magnet:?xt=urn:btih:e3b0c44298fc1c149afbf4c8996fb92427ae41e4"
	gotInfo := make(chan struct{})
	close(gotInfo)
	dropped := &closedTorrent{mockTorrent: &mockTorrent{hash: hash, gotInfo: gotInfo, info: &metainfo.Info{Name: "old"}}}
	dropped.closed.Set()
	fresh := &mockTorrent{hash: hash, gotInfo: gotInfo, info: &metainfo.Info{Name: "fresh"}}

	var adds []fs.Torrent
	mockC := &mockTorrentClient{
		addMagnetFunc: func(string) (fs.Torrent, error) {
			if len(adds) == 0 {
				adds = append(adds, dropped)
			} else {
				adds = append(adds, fresh)
			}
			return adds[len(adds)-1], nil
		},
	}
	stats := NewStats()
	svc := NewService(nil, &MockLoaderAdder{}, stats, mockC, 1, 1, true, false, nil)

	require.NoError(t, svc.AddMagnet("r1", magnet))
	require.Equal(t, []fs.Torrent{dropped, fresh}, adds)
	require.Equal(t, map[string]fs.Torrent{hash.HexString(): fresh}, stats.GetTorrentsInRoute("r1"))
}

// When a torrent was added is kept from the first time, over adding it again and a restart, and
// goes with the torrent.
func TestService_RecordsWhenAdded(t *testing.T) {
	const h = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4"
	const magnet = "magnet:?xt=urn:btih:" + h
	mockT := &mockTorrent{hash: metainfo.NewHashFromHex(h), name: "Film", info: &metainfo.Info{Name: "Film", PieceLength: 1 << 20, Length: 5 << 20}}
	client := &mockTorrentClient{
		addMagnetFunc: func(string) (fs.Torrent, error) { return mockT, nil },
		torrentFunc:   func(metainfo.Hash) (fs.Torrent, bool) { return mockT, true },
	}
	db := &MockLoaderAdder{}
	stats := NewStats()
	svc := NewService(nil, db, stats, client, 1, 1, false, false, nil)
	require.NoError(t, svc.AddMagnet("films", magnet))
	first := stats.Brief()[0]
	require.WithinDuration(t, time.Now(), first.Added, time.Minute)
	require.Equal(t, int64(5<<20), first.Size)
	require.NoError(t, svc.AddMagnet("films", magnet))
	require.Equal(t, first.Added, stats.Brief()[0].Added)
	settling := func(s *Stats, after time.Duration) bool {
		s.mut.Lock()
		defer s.mut.Unlock()
		return s.stats(time.Now().Add(after), mockT, false).Settling
	}
	require.True(t, settling(stats, 0), "its files may still be chosen")
	require.False(t, settling(stats, settleFor))
	stats.settled(h)
	require.NoError(t, svc.AddMagnet("films", magnet))
	require.False(t, settling(stats, 0), "it was here already")

	db.Magnets = map[string][]string{"films": {magnet}}
	stats = NewStats()
	svc = NewService(nil, db, stats, client, 1, 1, false, false, nil)
	_, err := svc.Load()
	require.NoError(t, err)
	svc.loadWg.Wait()
	require.True(t, first.Added.Equal(stats.Brief()[0].Added))
	require.False(t, settling(stats, 0), "nor is it new after a restart")

	stats.Del("films", h)
	require.False(t, stats.addedKnown(h))
}

func TestService_Loading(t *testing.T) {
	const slow = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4"
	const bad = "3b5b68df56502da2f1fb89eb5b3cba14d3345c2f"
	gotInfo := make(chan struct{})
	client := &mockTorrentClient{addMagnetFunc: func(m string) (fs.Torrent, error) {
		if strings.Contains(m, bad) {
			return nil, errors.New("no")
		}
		return &mockTorrent{hash: metainfo.NewHashFromHex(slow), gotInfo: gotInfo}, nil
	}}
	db := &MockLoaderAdder{MockLoader: MockLoader{Magnets: map[string][]string{"films": {"magnet:?xt=urn:btih:" + slow, "magnet:?xt=urn:btih:" + bad}}}}
	svc := NewService(nil, db, NewStats(), client, 60, 1, false, false, nil)
	_, err := svc.Load()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return svc.Loading() == LoadProgress{Total: 2, Pending: 1, Failed: 1}
	}, 5*time.Second, 5*time.Millisecond)
	close(gotInfo)
	svc.loadWg.Wait()
	require.Equal(t, LoadProgress{Total: 2, Failed: 1}, svc.Loading())
}

// A torrent the database has, whose metadata doesn't come after a restart, stays listed, so that an
// app can remove it. It used to be left out, and tried again at every start.
func TestService_Load_KeepsListingATorrentWithoutMetadata(t *testing.T) {
	const h = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4"
	mockT := &mockTorrent{hash: metainfo.NewHashFromHex(h), gotInfo: make(chan struct{})}
	client := &mockTorrentClient{
		addMagnetFunc: func(string) (fs.Torrent, error) { return mockT, nil },
		torrentFunc:   func(metainfo.Hash) (fs.Torrent, bool) { return mockT, true },
	}
	db := &MockLoaderAdder{MockLoader: MockLoader{Magnets: map[string][]string{"films": {"magnet:?xt=urn:btih:" + h}}}}
	stats := NewStats()
	svc := NewService(nil, db, stats, client, 1, 1, false, false, nil)
	defer svc.Close()
	_, err := svc.Load()
	require.NoError(t, err)
	svc.loadWg.Wait()

	require.Equal(t, LoadProgress{Total: 1}, svc.Loading())
	require.Contains(t, stats.GetTorrentsInRoute("films"), h)
	require.Zero(t, mockT.drops)

	require.NoError(t, svc.RemoveFor("films", h, false))
	require.Empty(t, stats.GetTorrentsInRoute("films"))
}
