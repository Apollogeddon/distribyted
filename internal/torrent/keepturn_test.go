package torrent

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/stretchr/testify/require"
)

// silentPieces are pieces that never come.
type silentPieces struct{ asked int }

func (*silentPieces) PieceState(int) (st torrent.PieceState) {
	st.Ok = true
	st.Priority = torrent.PiecePriorityNormal
	return st
}
func (*silentPieces) Piece(int) torrent.Piece   { panic("not asked about") }
func (p *silentPieces) DownloadPieces(int, int) { p.asked++ }
func (*silentPieces) CancelPieces(int, int)     {}

// One that holds back for someone watching keeps its turn, as whichever had it next would hold back too.
func TestKeeper_HoldingBackForPlaybackDoesNotLoseATurn(t *testing.T) {
	s := NewService(nil, &MockLoaderAdder{}, NewStats(), nil, 1, 1, false, false, NewTimings()) // outside, as its workers go on
	t.Cleanup(s.cancel)
	synctest.Test(t, func(t *testing.T) {
		content := []byte("0123456789else")
		d, _ := newTestCopy(t, content)
		start := time.Now()
		watching := func() (playing, hungry bool) {
			short := time.Since(start) < time.Hour
			return short, short
		}
		k := &keeper{s: s, jobs: map[string]*keepJob{}, running: map[*keepJob]*keepRunning{}, playback: watching}
		for _, hash := range []string{"a", "b", "c", "waits"} {
			j := &keepJob{hash: hash, cur: d}
			if k.jobs[hash] = j; hash != "waits" {
				k.running[j] = &keepRunning{}
			}
		}
		require.True(t, k.othersWait())
		stats := torrent.TorrentStats{}
		stats.ActivePeers = 1
		r := &copyRun{
			k: k, j: k.jobs["a"], d: d, plan: d.planned(), pt: &silentPieces{}, buf: make([]byte, 10),
			t:    &mockTorrent{info: keepInfo(content, 10), stats: stats},
			todo: []int{0, 1}, asked: map[int]askedPiece{}, hashes: map[string]bool{},
		}

		require.ErrorIs(t, r.fetch(t.Context()), errKeepTurn)
		took := time.Since(start)
		require.Greater(t, took, time.Hour, "it lost its turn while someone watching ran short")
		require.InDelta(t, (keepStall + keepBackOff).Seconds(), (took - time.Hour).Seconds(), 1, "one that gets nothing goes on for too long")
	})
}

// It says that it waits for someone watching from when it has got nothing for a while, until it gets a piece
// or nobody watches any more.
func TestCopyRun_SaysThatItYields(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &copyRun{j: &keepJob{}, playing: true}
		note := func(peers int) bool {
			r.noteYielding(peers)
			return r.j.yielding.Load()
		}
		r.hungryAt = time.Now()
		require.True(t, note(0), "it has no peers as it asks for nothing")
		time.Sleep(keepBackOff + time.Second)
		require.True(t, note(1), "it asks for a piece again, but has none yet")
		require.False(t, note(0), "nobody to get it from")
		r.wroteAt = time.Now()
		require.False(t, note(1), "it got a piece")
		r.hungryAt = time.Now()
		require.False(t, note(1), "it got one just now")
		time.Sleep(yieldingAfter)
		r.hungryAt = time.Now()
		require.True(t, note(1))
		r.playing = false
		require.False(t, note(1), "nobody watches any more")
		r.playing, r.gaveWay = true, true
		r.hungryAt = time.Time{}
		require.True(t, note(1), "streams come first")
	})
}
