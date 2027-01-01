package torrent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/rs/zerolog/log"
	"golang.org/x/time/rate"

	"github.com/Apollogeddon/distribyted/internal/config"
)

const (
	// speedBurst is how much can come at once under a limit. It never changes, as the client reads as much as
	// it was before asking, and fails on a smaller one. It has to hold the largest read or request.
	speedBurst = 1 << 20
	// scheduleEvery is how often the clock is looked at for the slower hours.
	scheduleEvery = 5 * time.Second
)

// Rates are bytes a second down and up, where 0 is no limit.
type Rates struct{ Down, Up int64 }

// Speed is how fast the client may transfer: the usual limits, or while slower is on, the slower ones.
type Speed struct {
	down, up *rate.Limiter
	path     string // where whether slower is on is kept, or "" for nowhere
	clock    func() time.Time

	mu          sync.Mutex
	usual, slow Rates
	hours       config.Hours
	slower      bool
	withinHours bool
}

type speedRecord struct {
	Slower bool `json:"slower"`
	// Hours are the slower hours, and Within whether it was in them, to tell whether they changed, began or ended
	// while it was off.
	Hours  string `json:"hours,omitempty"`
	Within bool   `json:"within,omitempty"`
}

// NewSpeed has no limits yet. Whether slower speeds are on is kept in the file at path, over restarts.
func NewSpeed(path string) *Speed {
	s := &Speed{
		down: rate.NewLimiter(rate.Inf, speedBurst), up: rate.NewLimiter(rate.Inf, speedBurst),
		path: path, clock: time.Now,
	}
	if path == "" {
		return s
	}
	var r speedRecord
	if err := readRecord(path, &r); err != nil {
		log.Warn().Err(err).Str("path", path).Msg("can't tell whether slower speeds were on")
	}
	s.slower = r.Slower
	if h, err := config.ParseHours(r.Hours); err == nil {
		s.hours, s.withinHours = h, r.Within
	}
	return s
}

// readRecord reads what's kept in a small file of its own, which is nothing at first.
func readRecord(path string, into any) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}

// Limit has the client keep to the limits (NewClient).
func (s *Speed) Limit(c *torrent.ClientConfig) {
	c.DownloadRateLimiter, c.UploadRateLimiter = s.down, s.up
}

// Set takes the limits from the configuration. They apply at once to what comes next: a connection already waiting its
// turn under a lower limit, which the client works out beforehand, still waits that long.
func (s *Speed) Set(t *config.TorrentGlobal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usual = Rates{t.DownloadLimit << 10, t.UploadLimit << 10}
	s.slow = Rates{t.SlowerDownloadLimit << 10, t.SlowerUploadLimit << 10}
	hours, err := config.ParseHours(t.SlowerHours)
	if err == nil && hours != s.hours {
		was := s.hours.Any() && s.withinHours
		s.hours, s.withinHours = hours, hours.Any() && hours.Has(s.clock())
		if hours.Any() || was {
			s.slower = s.withinHours
		}
		s.keep()
	}
	s.lookLocked()
	s.apply()
}

// Run turns slower on and off as its hours begin and end, until ctx is done. In between, it stays as SetSlower has it.
func (s *Speed) Run(ctx context.Context) {
	tick := time.NewTicker(scheduleEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.look()
		}
	}
}

func (s *Speed) look() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookLocked()
}

func (s *Speed) lookLocked() {
	within := s.hours.Any() && s.hours.Has(s.clock())
	if within == s.withinHours {
		return
	}
	s.withinHours, s.slower = within, within
	s.keep()
	s.apply()
	log.Info().Bool("slower", within).Msg("the slower hours began or ended")
}

// SetSlower turns slower speeds on or off.
func (s *Speed) SetSlower(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.slower = on
	s.keep()
	s.apply()
}

// ToggleSlower turns them on if they're off, and off if they're on.
func (s *Speed) ToggleSlower() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.slower = !s.slower
	s.keep()
	s.apply()
}

// Slower reports whether slower speeds are on.
func (s *Speed) Slower() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.slower
}

// Rates are the limits in force.
func (s *Speed) Rates() Rates {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ratesLocked()
}

func (s *Speed) ratesLocked() Rates {
	r := s.usual
	if s.slower && s.slow.Down > 0 {
		r.Down = s.slow.Down
	}
	if s.slower && s.slow.Up > 0 {
		r.Up = s.slow.Up
	}
	return r
}

func (s *Speed) apply() {
	r := s.ratesLocked()
	for l, n := range map[*rate.Limiter]int64{s.down: r.Down, s.up: r.Up} {
		limit := rate.Inf
		if n > 0 {
			limit = rate.Limit(n)
		}
		if l.Limit() != limit {
			l.SetLimit(limit)
		}
	}
}

func (s *Speed) keep() {
	if s.path == "" {
		return
	}
	b, err := json.Marshal(speedRecord{Slower: s.slower, Hours: s.hours.String(), Within: s.withinHours})
	if err == nil {
		err = config.WriteWhole(s.path, b)
	}
	if err != nil {
		log.Error().Err(err).Str("path", s.path).Msg("saving whether slower speeds are on")
	}
}
