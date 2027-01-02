package testenv

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/stretchr/testify/require"
)

// gustyDialer sends nothing for calm out of every cycle, as peers do who are slow to send the
// next pieces or go away, and the link's speed the rest of the time.
type gustyDialer struct {
	ThrottledDialer
	start       time.Time
	cycle, calm time.Duration
}

func (d gustyDialer) Dial(ctx context.Context, addr string) (net.Conn, error) {
	c, err := d.ThrottledDialer.Dial(ctx, addr)
	if err != nil {
		return nil, err
	}
	return gustyConn{c, d}, nil
}

type gustyConn struct {
	net.Conn
	d gustyDialer
}

func (c gustyConn) Read(p []byte) (int, error) {
	if left := c.d.calm - (time.Since(c.d.start)+c.d.cycle-c.d.calm)%c.d.cycle; left > 0 {
		time.Sleep(left)
	}
	return c.Conn.Read(p)
}

// playGusty plays the first n bytes of a file at rate bytes a second from peers that come and go,
// and returns how long play stood still for want of data, once it was past settle.
func playGusty(tb testing.TB, n, settle, rate int) time.Duration {
	tb.Helper()
	const pieceLen = 1 << 20
	seeder, err := NewSeeder()
	require.NoError(tb, err)
	defer seeder.Stop()
	content := randomContent(77, 96<<20)
	mi, err := seeder.AddPack("show", []PackFile{{[]string{"1.mkv"}, content}, {[]string{"2.txt"}, []byte("x")}}, pieceLen)
	require.NoError(tb, err)
	app, err := NewTestAppNoDefaultDialer()
	require.NoError(tb, err)
	defer app.Close()
	d := gustyDialer{ThrottledDialer{Latency: 20 * time.Millisecond, BytesPerSecond: 6 << 20}, time.Now(), 12 * time.Second, 6 * time.Second}
	app.Client.AddDialer(d)
	require.NoError(tb, app.Service.AddTorrentMetaInfo("tv", &mi))
	t, ok := app.Client.Torrent(mi.HashInfoBytes())
	require.True(tb, ok)
	t.AddPeers([]torrent.PeerInfo{{Addr: stringAddr(loopback(seeder.PeerAddr())), Trusted: true}})

	f, err := app.FS.Open("/tv/show/1.mkv")
	require.NoError(tb, err)
	defer func() { _ = f.Close() }()
	buf := make([]byte, 128<<10)
	var stood time.Duration
	var due time.Time
	for off := 0; off < n; off += len(buf) {
		_, err := f.ReadAt(buf, int64(off))
		require.NoError(tb, err)
		if late := time.Since(due); off == 0 {
			due = time.Now()
		} else if late > 0 {
			if off >= settle {
				stood += late
			}
			due = time.Now()
		}
		due = due.Add(time.Duration(len(buf)) * time.Second / time.Duration(rate))
		time.Sleep(time.Until(due))
	}
	return stood
}

// Peers who send in bursts are fast enough on average, so play goes on through their pauses once
// it has had one burst to get ahead in. It stood still for over 20 seconds when nothing was asked
// for while play read what was on disk, and for over 10 with one piece asked for.
func TestPlayAhead_RidesOutPauses(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	stood := playGusty(t, 56<<20, 16<<20, 3<<19)
	t.Logf("stood still for %v", stood)
	require.Less(t, stood, 2*time.Second)
}
