package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"github.com/Apollogeddon/distribyted/internal/config"
	"github.com/Apollogeddon/distribyted/internal/torrent"
)

// Speed limits, and pausing, as qBittorrent's API has them. Limits are bytes a second there, 0 for none. What an app
// sets is saved as on the Setup page, so one that the configuration file sets is turned down with a conflict rather
// than taken and ignored. Whether the slower speeds are on is no setting, and can always change.

// speedKeys are the settings of the limits, by qBittorrent's name.
var speedKeys = map[string]string{
	"dl_limit":     "torrent.download_limit",
	"up_limit":     "torrent.upload_limit",
	"alt_dl_limit": "torrent.slower_download_limit",
	"alt_up_limit": "torrent.slower_upload_limit",
}

// limitsOf are the limits set, in bytes, by those names.
func limitsOf(t *config.TorrentGlobal) map[string]int64 {
	if t == nil {
		t = &config.TorrentGlobal{}
	}
	return map[string]int64{
		"dl_limit": t.DownloadLimit << 10, "up_limit": t.UploadLimit << 10,
		"alt_dl_limit": t.SlowerDownloadLimit << 10, "alt_up_limit": t.SlowerUploadLimit << 10,
	}
}

// kbText is a limit of an app as a setting. Rounded up, so that a small one doesn't become none.
func kbText(bytes int64) string { return strconv.FormatInt((max(bytes, 0)+1023)>>10, 10) }

// session is the speeds and the settings, for the API and the Setup page.
type session struct {
	speed *torrent.Speed
	ch    *config.Handler
}

// preferences adds the real ones to qBittorrent's preferences.
func (s session) preferences(pref gin.H) {
	t := s.ch.Now().Torrent
	for name, n := range limitsOf(t) {
		pref[name] = n
	}
	h := qBitDefaultHours
	on := false
	if t != nil {
		if set, err := config.ParseHours(t.SlowerHours); err == nil && set.Any() {
			h, on = set, true
		}
	}
	pref["scheduler_enabled"] = on
	pref["schedule_from_hour"], pref["schedule_from_min"] = h.From/60, h.From%60
	pref["schedule_to_hour"], pref["schedule_to_min"] = h.To/60, h.To%60
	pref["scheduler_days"] = 0 // every day
}

// qBitDefaultHours are those qBittorrent begins with, for when there are none.
var qBitDefaultHours = config.Hours{From: 8 * 60, To: 20 * 60}

// transfer adds the limits in force to what transfer/info and sync/maindata say.
func (s session) transfer(state gin.H) gin.H {
	r := s.speed.Rates()
	state["dl_rate_limit"], state["up_rate_limit"] = r.Down, r.Up
	state["use_alt_speed_limits"] = s.speed.Slower()
	return state
}

// change saves settings, leaving out those that are so already, so that an app may send all it read back.
func (s session) change(c *gin.Context, changes map[string]string) {
	if len(changes) > 0 {
		if err := s.ch.Change(changes); err != nil {
			status := http.StatusInternalServerError
			if bad := (*config.SettingError)(nil); errors.As(err, &bad) {
				status = http.StatusBadRequest
			}
			if errors.Is(err, config.ErrFixed) {
				status = http.StatusConflict
			}
			log.Warn().Err(err).Msg("a setting wasn't changed via qBit API")
			c.String(status, err.Error())
			return
		}
	}
	c.String(http.StatusOK, "Ok.")
}

func (s session) setPreferences(c *gin.Context) {
	text, _ := qBitParam(c, "json")
	if text == "" {
		c.String(http.StatusOK, "Ok.")
		return
	}
	var asked map[string]any
	if err := json.Unmarshal([]byte(text), &asked); err != nil {
		c.String(http.StatusBadRequest, "json isn't an object")
		return
	}
	changes := map[string]string{}
	now := s.ch.Now().Torrent
	limits := limitsOf(now)
	for name, key := range speedKeys {
		v, ok := asked[name]
		if !ok {
			continue
		}
		n, ok := v.(float64)
		if !ok || n > 1<<41 {
			c.String(http.StatusBadRequest, name+" isn't a number, or is too large")
			return
		}
		if text := kbText(int64(n)); text != kbText(limits[name]) {
			changes[key] = text
		}
	}
	hours, err := hoursAsked(now, asked)
	if err != nil {
		c.String(http.StatusBadRequest, err.Error())
		return
	}
	if was := slowerHours(now); hours != was {
		changes["torrent.slower_hours"] = hours
	}
	s.change(c, changes)
}

func slowerHours(t *config.TorrentGlobal) string {
	if t == nil {
		return ""
	}
	h, _ := config.ParseHours(t.SlowerHours)
	return h.String()
}

// hoursAsked are the slower hours once the scheduler's preferences asked for are set. Its times mean nothing while
// it's off, and aren't kept then.
func hoursAsked(t *config.TorrentGlobal, asked map[string]any) (string, error) {
	was := slowerHours(t)
	on := was != ""
	if v, ok := asked["scheduler_enabled"]; ok {
		if on, ok = v.(bool); !ok {
			return "", errors.New("scheduler_enabled isn't true or false")
		}
	}
	if !on {
		return "", nil
	}
	if d, ok := asked["scheduler_days"]; ok && d != float64(0) {
		return "", errors.New("scheduler_days can only be 0, for every day")
	}
	h, err := config.ParseHours(was)
	if err != nil || !h.Any() {
		h = qBitDefaultHours
	}
	for end, name := range map[*int]string{&h.From: "from", &h.To: "to"} {
		hour, minute := *end/60, *end%60
		for part, into := range map[string]*int{"hour": &hour, "min": &minute} {
			v, ok := asked["schedule_"+name+"_"+part]
			if !ok {
				continue
			}
			n, ok := v.(float64)
			if !ok || n < 0 || n > 59 || part == "hour" && n > 23 {
				return "", fmt.Errorf("schedule_%s_%s isn't a time", name, part)
			}
			*into = int(n)
		}
		*end = hour*60 + minute
	}
	if !h.Any() {
		return "", errors.New("the scheduler begins and ends at the same time")
	}
	return h.String(), nil
}

// speedLimitsMode is 1 while the slower speeds are on.
func (s session) speedLimitsMode(c *gin.Context) {
	mode := "0"
	if s.speed.Slower() {
		mode = "1"
	}
	c.String(http.StatusOK, mode)
}

func (s session) toggleSpeedLimitsMode(c *gin.Context) {
	s.speed.ToggleSlower()
	c.String(http.StatusOK, "")
}

func (s session) setSpeedLimitsMode(c *gin.Context) {
	mode, _ := qBitParam(c, "mode")
	if mode != "0" && mode != "1" {
		c.String(http.StatusBadRequest, "'mode': invalid argument")
		return
	}
	s.speed.SetSlower(mode == "1")
	c.String(http.StatusOK, "")
}

// limit answers the limit in force that of chooses, and setLimit sets it: the usual one, or while the slower speeds
// are on, the slower, as in qBittorrent.
func limit(s session, of func(torrent.Rates) int64) gin.HandlerFunc {
	return func(c *gin.Context) { c.String(http.StatusOK, strconv.FormatInt(of(s.speed.Rates()), 10)) }
}

func setLimit(s session, name string) gin.HandlerFunc {
	return func(c *gin.Context) {
		text, _ := qBitParam(c, "limit")
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			c.String(http.StatusBadRequest, "limit isn't a number")
			return
		}
		name := name
		if s.speed.Slower() {
			name = "alt_" + name
		}
		changes := map[string]string{}
		if kbText(n) != kbText(limitsOf(s.ch.Now().Torrent)[name]) {
			changes[speedKeys[name]] = kbText(n)
		}
		s.change(c, changes)
	}
}

// pauser pauses torrents, and goes on with them.
type pauser interface {
	Pause(hashes []string) error
	Resume(hashes []string) error
}

func qBitTorrentsPauseHandler(s pauser, pause bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		text, sent := qBitParam(c, "hashes")
		if !sent {
			c.String(http.StatusBadRequest, "Missing required parameters: hashes")
			return
		}
		hashes := slices.DeleteFunc(strings.Split(strings.ToLower(text), "|"), func(h string) bool { return h == "" })
		change := s.Resume
		if pause {
			change = s.Pause
		}
		if err := change(hashes); err != nil {
			log.Error().Err(err).Msg("problem pausing torrents, or going on with them, via qBit API")
			c.String(http.StatusInternalServerError, err.Error())
			return
		}
		c.String(http.StatusOK, "")
	}
}

// pause describes a torrent that's paused. It never looks like one that failed, or that an app may remove or look for
// again: with something left it waits, and with all of it here it's complete, but short of its limit for seeding.
func (q *qBitTorrent) pause() {
	q.Eta = qBitNoEta
	q.RatioLimit = -2
	if q.AmountLeft > 0 || q.State == qBitStateMetadata {
		q.State = qBitStatePaused
		return
	}
	q.State = qBitStateSaved
	q.Eta = 0
}
