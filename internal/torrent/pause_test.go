package torrent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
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
