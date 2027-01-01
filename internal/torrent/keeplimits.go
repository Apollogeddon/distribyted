package torrent

import "github.com/Apollogeddon/distribyted/internal/config"

// KeepLimits are how much is saved to disk at a time, and when. They can change while torrents are being saved.
type KeepLimits struct {
	// AtOnce is how many torrents are saved at a time.
	AtOnce int
	// SpaceLeft is how many bytes are left free on the disk, for whatever else writes to it.
	SpaceLeft int64
	// StreamsFirst has saving wait for as long as anything is played. Without it, it only takes less, and waits
	// while what's played is short of data.
	StreamsFirst bool
}

// fullMargin is how far into SpaceLeft those being saved already may go, as how much they need was worked out at
// their start and others write to the disk too.
const fullMargin = 512 << 20

// floor is how much is left free whatever happens.
func (l KeepLimits) floor() int64 { return max(l.SpaceLeft-fullMargin, l.SpaceLeft/2) }

func defaultKeepLimits() KeepLimits {
	return KeepLimits{AtOnce: config.DefaultSaveAtOnce, SpaceLeft: config.DefaultSaveSpaceLeft << 20}
}

// KeepLimitsOf are those of a configuration.
func KeepLimitsOf(t *config.TorrentGlobal) KeepLimits {
	l := defaultKeepLimits()
	if t.SaveAtOnce > 0 {
		l.AtOnce = t.SaveAtOnce
	}
	if t.SaveSpaceLeft != 0 {
		l.SpaceLeft = max(t.SaveSpaceLeft, 0) << 20
	}
	l.StreamsFirst = t.StreamsFirst
	return l
}

// SetKeepLimits changes them at once. With fewer at a time, those being saved finish first.
func (s *Service) SetKeepLimits(l KeepLimits) {
	s.keepLimits.Store(&l)
	if s.keeper != nil {
		s.keeper.nudge()
	}
}

func (k *keeper) limits() KeepLimits {
	if l := k.s.keepLimits.Load(); l != nil {
		return *l
	}
	return defaultKeepLimits()
}
