package torrent

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/dht/v2"
	"github.com/anacrolix/dht/v2/krpc"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/Apollogeddon/distribyted/internal/testport"
)

func TestMergePeers(t *testing.T) {
	require.Equal(t, []string{"a", "b", "c"}, mergePeers([]string{"a", "b"}, []string{"b", "c"}, 5), "the latest first, no repeats")
	require.Equal(t, []string{"a", "b"}, mergePeers([]string{"a"}, []string{"b", "c"}, 2), "at most max")
	require.Empty(t, mergePeers(nil, nil, 5))
}

// peerTorrent is a mockTorrent that records the peers it's given.
type peerTorrent struct {
	*mockTorrent
	mu    *sync.Mutex
	added *[]string
}

func (t peerTorrent) AddPeers(pis []torrent.PeerInfo) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, pi := range pis {
		*t.added = append(*t.added, pi.Addr.String())
	}
	return len(pis)
}

func (t peerTorrent) addedPeers() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), *t.added...)
}

// TestService_OfferPeers: a torrent is given its saved peers when it's added and when a
// read starts, at most once per peerOfferInterval, and they're forgotten with it.
func TestService_OfferPeers(t *testing.T) {
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	gotInfo := make(chan struct{})
	close(gotInfo)
	var added []string
	tor := peerTorrent{
		mockTorrent: &mockTorrent{hash: hash, name: "film", gotInfo: gotInfo},
		mu:          &sync.Mutex{},
		added:       &added,
	}
	c := &mockTorrentClient{
		addMagnetFunc: func(string) (fs.Torrent, error) { return tor, nil },
		torrentFunc:   func(metainfo.Hash) (fs.Torrent, bool) { return tor, true },
	}
	db := &MockLoaderAdder{}
	require.NoError(t, db.SavePeers(hash.HexString(), []string{"1.2.3.4:6881", "not an address", "5.6.7.8:51413"}))

	svc := NewService(nil, db, NewStats(), c, 1, 1, false, false, nil)
	require.NoError(t, svc.AddMagnet("films", "magnet:?xt=urn:btih:"+hash.HexString()))
	require.Equal(t, []string{"1.2.3.4:6881", "5.6.7.8:51413"}, tor.addedPeers(), "given on add, bad addresses skipped")

	svc.offerPeersOnRead(hash.String())
	time.Sleep(50 * time.Millisecond)
	require.Len(t, tor.addedPeers(), 2, "not again within peerOfferInterval")

	svc.mu.Lock()
	svc.peersOffered[hash.HexString()] = time.Now().Add(-peerOfferInterval)
	svc.mu.Unlock()
	svc.offerPeersOnRead(hash.String())
	require.Eventually(t, func() bool {
		return len(tor.addedPeers()) == 4
	}, time.Second, 10*time.Millisecond, "given again when a read starts later")

	require.NoError(t, svc.FindPeers(hash.HexString()))
	require.Len(t, tor.addedPeers(), 6, "given at once when someone asks")
	require.Error(t, svc.FindPeers("0000"))

	require.NoError(t, svc.RemoveFromHash("films", hash.HexString()))
	require.Empty(t, db.LoadPeers(hash.HexString()), "forgotten with the torrent")
}

// searchingClient is a client whose DHT searches last until they're cancelled.
type searchingClient struct {
	*mockTorrentClient
	searches chan context.Context
}

func (c searchingClient) SearchDHT(ctx context.Context, _ metainfo.Hash) {
	c.searches <- ctx
	<-ctx.Done()
}

// Pressing the button again and again keeps to one DHT search per torrent, which ends with the
// service.
func TestService_FindPeers_OneSearch(t *testing.T) {
	hash := metainfo.NewHashFromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4")
	tor := &mockTorrent{hash: hash, name: "film"}
	c := searchingClient{&mockTorrentClient{}, make(chan context.Context, 10)}
	stats := NewStats()
	stats.Add("films", tor)
	svc := NewService(nil, &MockLoaderAdder{}, stats, c, 1, 1, false, false, nil)

	for range 5 {
		require.NoError(t, svc.FindPeers(hash.HexString()))
	}
	ctx := <-c.searches
	_, limited := ctx.Deadline()
	require.True(t, limited, "a search can't last for ever")
	svc.cancel()
	<-ctx.Done()
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return len(svc.dhtSearches) == 0
	}, time.Second, 10*time.Millisecond, "forgotten once it ends, so it can be asked for again")
	require.Empty(t, c.searches, "the other presses started none")
}

// silentDHT is a DHT server whose announces find nobody and never end.
type silentDHT struct{ announced chan struct{} }

func (silentDHT) Stats() any                  { return nil }
func (silentDHT) ID() (id [20]byte)           { return id }
func (silentDHT) Addr() net.Addr              { return &net.UDPAddr{} }
func (silentDHT) AddNode(krpc.NodeInfo) error { return nil }
func (silentDHT) Ping(*net.UDPAddr)           {}
func (silentDHT) WriteStatus(io.Writer)       {}
func (d silentDHT) Announce([20]byte, int, bool) (torrent.DhtAnnounce, error) {
	d.announced <- struct{}{}
	return &silentAnnounce{peers: make(chan dht.PeersValues)}, nil
}

type silentAnnounce struct {
	peers chan dht.PeersValues
	once  sync.Once
}

func (a *silentAnnounce) Close()                        { a.once.Do(func() { close(a.peers) }) }
func (a *silentAnnounce) Peers() <-chan dht.PeersValues { return a.peers }

func TestClientWrapper_SearchDHT(t *testing.T) {
	add := func(private bool) (ClientWrapper, *torrent.Torrent, silentDHT) {
		client, err := testport.Listen(func(port int) (*torrent.Client, error) {
			cfg := torrent.TestingConfig(t)
			cfg.ListenPort = port
			return torrent.NewClient(cfg)
		})
		require.NoError(t, err)
		t.Cleanup(func() { client.Close() })
		b, err := bencode.Marshal(metainfo.Info{Name: "film", PieceLength: 16384, Pieces: make([]byte, 20), Length: 10, Private: &private})
		require.NoError(t, err)
		tor, err := client.AddTorrent(&metainfo.MetaInfo{InfoBytes: b})
		require.NoError(t, err)
		d := silentDHT{make(chan struct{}, 10)}
		client.AddDhtServer(d)
		return ClientWrapper{client}, tor, d
	}
	search := func(ctx context.Context, c ClientWrapper, h metainfo.Hash) chan struct{} {
		ended := make(chan struct{})
		go func() { defer close(ended); c.SearchDHT(ctx, h) }()
		return ended
	}
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal(what)
		}
	}

	c, tor, d := add(false)
	ctx, cancel := context.WithCancel(t.Context())
	ended := search(ctx, c, tor.InfoHash())
	wait(d.announced, "the DHT wasn't asked")
	cancel()
	wait(ended, "the search outlived its context")

	ended = search(t.Context(), c, tor.InfoHash())
	wait(d.announced, "the DHT wasn't asked again")
	tor.Drop()
	wait(ended, "the search outlived its torrent")

	c, tor, d = add(true)
	wait(search(t.Context(), c, tor.InfoHash()), "a private torrent's search didn't return at once")
	require.Empty(t, d.announced, "a private torrent's peers come from its tracker only")
}
