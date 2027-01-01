package torrent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/Apollogeddon/distribyted/internal/config"
)

func TestSpeed_Limits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "speed.json")
	s := NewSpeed(path)
	var c torrent.ClientConfig
	s.Limit(&c)
	require.Equal(t, rate.Inf, c.DownloadRateLimiter.Limit(), "none unless set")

	conf := &config.TorrentGlobal{DownloadLimit: 1000, SlowerDownloadLimit: 10, UploadLimit: 50}
	s.Set(conf)
	require.Equal(t, Rates{1000 << 10, 50 << 10}, s.Rates())
	require.InDelta(t, 1000<<10, float64(c.DownloadRateLimiter.Limit()), 0)
	s.ToggleSlower()
	require.Equal(t, Rates{10 << 10, 50 << 10}, s.Rates(), "one without a slower limit keeps to the usual")
	require.InDelta(t, 10<<10, float64(c.DownloadRateLimiter.Limit()), 0)
	require.Equal(t, speedBurst, c.DownloadRateLimiter.Burst(), "the client fails on one that shrank")

	// over a restart, and a change of something else
	s = NewSpeed(path)
	s.Set(conf)
	require.True(t, s.Slower())
	s.SetSlower(false)
	require.False(t, NewSpeed(path).Slower())

	require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
	require.False(t, NewSpeed(path).Slower())
}

func TestSpeed_Hours(t *testing.T) {
	path := filepath.Join(t.TempDir(), "speed.json")
	at := time.Date(2026, 1, 1, 21, 0, 0, 0, time.UTC)
	clock := func() time.Time { return at }
	s := NewSpeed(path)
	s.clock = clock
	conf := &config.TorrentGlobal{SlowerHours: "22:00-07:00"}
	s.Set(conf)
	require.False(t, s.Slower())
	at = at.Add(time.Hour)
	s.look()
	require.True(t, s.Slower())
	// turned off by hand, it stays so until they begin again
	s.SetSlower(false)
	s.Set(conf)
	s.look()
	require.False(t, s.Slower())
	at = at.Add(10 * time.Hour)
	s.look()
	require.False(t, s.Slower())
	at = at.Add(14 * time.Hour)
	s.look()
	require.True(t, s.Slower())

	// they ended while it was off
	at = at.Add(12 * time.Hour)
	s = NewSpeed(path)
	s.clock = clock
	s.Set(conf)
	require.False(t, s.Slower())
	// and hours that are taken away while they're on end it
	at = at.Add(12 * time.Hour)
	s.look()
	require.True(t, s.Slower())
	s.Set(&config.TorrentGlobal{})
	require.False(t, s.Slower())
}

// What was switched by hand lasts over a restart, until the hours begin or end.
func TestSpeed_ByHandOverARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "speed.json")
	at := time.Date(2026, 1, 1, 23, 0, 0, 0, time.UTC)
	conf := &config.TorrentGlobal{SlowerHours: "22:00-07:00"}
	start := func() *Speed {
		s := NewSpeed(path)
		s.clock = func() time.Time { return at }
		s.Set(conf)
		return s
	}
	s := start()
	require.True(t, s.Slower())
	s.SetSlower(false)
	require.False(t, start().Slower())
	at = at.Add(12 * time.Hour)
	s = start()
	require.False(t, s.Slower())
	s.SetSlower(true)
	require.True(t, start().Slower())
	conf.SlowerHours = "12:00-13:00"
	require.False(t, start().Slower(), "other hours")
}
