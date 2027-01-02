package http

import (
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

// The Setup page shows every setting, with those that the configuration file doesn't set to change, and pauses
// everything or slows it down. Logins, addresses, folders and routes are only ever shown.

type setup struct {
	session
	ss   *torrent.Stats
	svc  torrentService
	conf *config.Root
}

type setupPage struct {
	Cards  []setupCard
	Routes []setupRoute
	// Locked is whether none of it can be changed, which one line says for all.
	Locked bool
	Error  string
	Paused bool
	// Slower is the button for the slower speeds, or nil when there are none.
	Slower *slowerButton
}

type slowerButton struct {
	On       bool
	Question string
	// Inputs are the slower speeds that can be changed, which are asked for before it slows down.
	Inputs []setupInput
}

type setupCard struct {
	Title, Icon string
	Rows        []setupRow
}

type setupRow struct {
	Name, Value string
	// Note is more about it, in small.
	Note string
	// Input changes it, or is nil when the configuration file has the last word.
	Input *setupInput
	// Waits is whether it was changed to something that only the next start brings.
	Waits bool
}

type setupInput struct {
	Name, Label, Value string
	// Was is what it is now, sent along: a page left open mustn't undo what was changed elsewhere since.
	Was     string
	Options []setupOption
}

type setupOption struct{ Value, Label string }

type setupRoute struct{ Name, Value string }

// pick offers some numbers, and the one it's now. Those below 1 have a meaning of their own, such as no limit.
func pick(key, label string, now int64, text func(int64) string, offers ...int64) *setupInput {
	if !slices.Contains(offers, now) {
		offers = append(offers, now)
		slices.Sort(offers)
	}
	in := &setupInput{Name: key, Label: label, Value: strconv.FormatInt(now, 10)}
	for _, n := range offers {
		in.Options = append(in.Options, setupOption{strconv.FormatInt(n, 10), text(n)})
	}
	return in
}

// onOff is a switch. off has one that turns something off say so the other way around.
func onOff(key, label string, set, off bool) *setupInput {
	on, no := "true", "false"
	if off {
		on, no = no, on
	}
	return &setupInput{Name: key, Label: label, Value: strconv.FormatBool(set), Options: []setupOption{{on, "On"}, {no, "Off"}}}
}

const (
	// Fields that stand for two settings.
	connectsField = "connects"
	uploadField   = "upload"

	slowerKey     = "torrent.slower_hours"
	slowerDownKey = "torrent.slower_download_limit"
	slowerUpKey   = "torrent.slower_upload_limit"
	seedKey       = "torrent.seed"
	uploadKey     = "torrent.upload_limit"
	tcpKey        = "torrent.disable_tcp"
	utpKey        = "torrent.disable_utp"
)

// What the page offers, in KB a second and in MB.
var (
	speeds       = []int64{0, 512, 1 << 10, 2 << 10, 5 << 10, 10 << 10, 20 << 10, 50 << 10}
	slowerSpeeds = []int64{0, 128, 256, 512, 1 << 10, 2 << 10, 5 << 10, 10 << 10}
	hoursOffered = []string{"", "07:00-23:00", "09:00-17:00", "17:00-23:00", "23:00-07:00"}
)

// both is the input of a row that stands for two settings, and those of them that the file doesn't set. Without
// another choice left, there's no input.
func (s *setup) both(in *setupInput, keys ...string) (*setupInput, []string) {
	keys = slices.DeleteFunc(keys, s.ch.Fixed)
	if len(keys) == 0 || len(in.Options) < 2 {
		return nil, nil
	}
	return in, keys
}

// row can be changed when the file sets none of what its input stands for. typed is what was sent, when it couldn't
// be saved.
func (s *setup) row(name, value string, in *setupInput, typed map[string]string, keys ...string) setupRow {
	r := setupRow{Name: name, Value: value}
	if in == nil {
		return r
	}
	if len(keys) == 0 {
		keys = []string{in.Name}
	}
	if slices.ContainsFunc(keys, s.ch.Fixed) {
		return r
	}
	in.Was = in.Value
	if v, ok := typed[in.Name]; ok {
		in.Value = v
	}
	r.Input = in
	return r
}

func (s *setup) page(typed map[string]string) setupPage {
	now := s.ch.Now()
	t, l := now.Torrent, now.Log
	if t == nil {
		t = &config.TorrentGlobal{}
	}
	if l == nil {
		l = &config.Log{}
	}
	row := func(name, value string, in *setupInput, keys ...string) setupRow {
		return s.row(name, value, in, typed, keys...)
	}
	started := s.rowsAt(s.ch.Started())

	upload, uploadIs := "Off", "off"
	if t.Seed {
		upload, uploadIs = speedText(t.UploadLimit), strconv.FormatInt(t.UploadLimit, 10)
	}
	uploads := pick(uploadField, "Upload", t.UploadLimit, speedText, speeds...)
	if s.ch.Fixed(uploadKey) {
		uploads.Options = []setupOption{{uploads.Value, speedText(t.UploadLimit)}}
	}
	uploads.Value = uploadIs
	switch {
	case !s.ch.Fixed(seedKey):
		uploads.Options = append([]setupOption{{"off", "Off"}}, uploads.Options...)
	case !t.Seed:
		uploads.Options = nil
	}
	uploads, uploadKeys := s.both(uploads, seedKey, uploadKey)
	hours, _ := config.ParseHours(t.SlowerHours)
	connects := connectsBy(t)
	connectsIn, connectsKeys := s.both(s.connectsInput(t), tcpKey, utpKey)
	p := setupPage{
		Cards: []setupCard{
			{"Speed", "gauge", []setupRow{
				s.noted(row("Download", speedText(t.DownloadLimit), pick("torrent.download_limit", "Download", t.DownloadLimit, speedText, speeds...)), slowerDownKey, t.SlowerDownloadLimit),
				s.noted(row("Upload", upload, uploads, uploadKeys...), slowerUpKey, t.SlowerUploadLimit),
				row("Slower hours", hoursText(hours.String()), offerHours(hours.String())),
				row("Connections", connectionsText(int64(t.MaxConnsPerTorrent)), pick("torrent.max_conns_per_torrent", "Connections", int64(t.MaxConnsPerTorrent), connectionsText, 25, 50, 100, 200)),
			}},
			{"Saving to disk", "download", []setupRow{
				row("Saved in", orElse(strings.Join(t.SaveFolders, ", "), "Nowhere"), nil),
				row("Streams come first", onText(t.StreamsFirst), onOff("torrent.streams_first", "Streams come first", t.StreamsFirst, false)),
				row("Saved at once", strconv.Itoa(t.SaveAtOnce), pick("torrent.save_at_once", "Saved at once", int64(t.SaveAtOnce), plainText, 1, 2, 3, 5, 10)),
				row("Space to leave", sizeOrNone(t.SaveSpaceLeft), pick("torrent.save_space_left", "Space to leave", t.SaveSpaceLeft, sizeOrNone, -1, 1<<10, 5<<10, 10<<10, 20<<10, 50<<10)),
			}},
			{"Streaming", "play", []setupRow{
				row("Streamed from", s.streamedFrom(), nil),
				row("Wait for a magnet link", secondsText(int64(t.AddTimeout)), pick("torrent.add_timeout", "Wait for a magnet link", int64(t.AddTimeout), secondsText, 60, 120, 300, 600)),
				row("Give up on a read", afterText(int64(t.ReadTimeout)), pick("torrent.read_timeout", "Give up on a read", int64(t.ReadTimeout), afterText, 30, 60, 120, 300)),
				row("Play before checking", onText(t.ResponsiveReads), onOff("torrent.responsive_reads", "Play before checking", t.ResponsiveReads, false)),
			}},
			{"Cache", "hard-drive", []setupRow{
				row("Size", sizeOrAny(t.GlobalCacheSize), pick("torrent.global_cache_size", "Cache size", t.GlobalCacheSize, sizeOrAny, -1, 2<<10, 5<<10, 10<<10, 20<<10, 50<<10, 100<<10)),
				row("Quick starts", percentText(t.ProtectedCachePercent), pick("torrent.protected_cache_percent", "Quick starts", t.ProtectedCachePercent, percentText, -1, 5, 10, 20, 30)),
				row("Scans read headers only", onText(t.ProbeReadahead), onOff("torrent.probe_readahead", "Scans read headers only", t.ProbeReadahead, false)),
				row("Largest file to unpack", sizeOrAny(t.ArchiveExtractLimit), pick("torrent.archive_extract_limit", "Largest file to unpack", t.ArchiveExtractLimit, sizeOrAny, -1, 1<<10, 2<<10, 4<<10, 10<<10, 20<<10)),
			}},
			{"Network", "waypoints", []setupRow{
				row("Connects by", connectsText[connects], connectsIn, connectsKeys...),
				row("DHT", onText(!t.DisableDHT), onOff("torrent.disable_dht", "DHT", t.DisableDHT, true)),
				row("IPv6", onText(!t.DisableIPv6), onOff("torrent.disable_ipv6", "IPv6", t.DisableIPv6, true)),
				row("UPnP", onText(!t.DisableUPnP), onOff("torrent.disable_upnp", "UPnP", t.DisableUPnP, true)),
			}},
			{"Log", "scroll-text", []setupRow{
				row("Detail", map[bool]string{false: "Normal", true: "Everything"}[l.Debug], logDetail(l.Debug)),
				row("Each file", sizeOrAny(int64(logFileSize(l))), pick("log.max_size", "Each log file", int64(logFileSize(l)), sizeOrAny, 10, 50, 100)),
				row("Old files", filesText(int64(l.MaxBackups)), pick("log.max_backups", "Old log files", int64(l.MaxBackups), filesText, 0, 2, 5, 10)),
				row("Kept for", daysText(int64(l.MaxAge)), pick("log.max_age", "Log files kept for", int64(l.MaxAge), daysText, 0, 7, 14, 30)),
			}},
		},
		Locked: true,
		Paused: s.ss != nil && s.ss.AllPaused(),
		Slower: s.slowerButton(t, typed),
	}
	for c := range p.Cards {
		for i := range p.Cards[c].Rows {
			r := &p.Cards[c].Rows[i]
			p.Locked = p.Locked && r.Input == nil
			r.Waits = r.Input != nil && started != nil && started[r.Name] != restartValue(t, l, r.Name)
		}
	}
	for _, r := range s.conf.Routes {
		v := "Streamed"
		if r.SaveFolder != "" {
			v = "Saved"
		}
		if r.Archives == config.ArchivesAsFiles {
			v += ", archives as files"
		}
		p.Routes = append(p.Routes, setupRoute{r.Name, v})
	}
	return p
}

// restartValue is what a row that needs a restart stands for, to tell whether it was changed since the start.
func restartValue(t *config.TorrentGlobal, l *config.Log, name string) any {
	switch name {
	case "Upload":
		return t.Seed
	case "Connections":
		return t.MaxConnsPerTorrent
	case "Give up on a read":
		return t.ReadTimeout
	case "Play before checking":
		return t.ResponsiveReads
	case "Quick starts":
		return t.ProtectedCachePercent
	case "Connects by":
		return connectsBy(t)
	case "DHT":
		return t.DisableDHT
	case "IPv6":
		return t.DisableIPv6
	case "UPnP":
		return t.DisableUPnP
	case "Each file":
		return logFileSize(l)
	case "Old files":
		return l.MaxBackups
	case "Kept for":
		return l.MaxAge
	}
	return nil
}

var restartRows = []string{
	"Upload", "Connections", "Give up on a read", "Play before checking", "Quick starts", "Connects by", "DHT", "IPv6", "UPnP",
	"Each file", "Old files", "Kept for",
}

func (s *setup) rowsAt(conf *config.Root) map[string]any {
	if conf == nil || conf.Torrent == nil || conf.Log == nil {
		return nil
	}
	out := map[string]any{}
	for _, name := range restartRows {
		out[name] = restartValue(conf.Torrent, conf.Log, name)
	}
	return out
}

// noted tells of the slower speed, if the file sets one. Others are in the dialog of the button.
func (s *setup) noted(r setupRow, key string, slower int64) setupRow {
	if slower > 0 && s.ch.Fixed(key) {
		r.Note = speedText(slower) + " when slower"
	}
	return r
}

// offerHours offers some hours, and those it has now.
func offerHours(now string) *setupInput {
	in := &setupInput{Name: slowerKey, Label: "Slower hours", Value: now}
	offers := hoursOffered
	if !slices.Contains(offers, now) {
		offers = append(slices.Clone(offers), now)
	}
	for _, v := range offers {
		in.Options = append(in.Options, setupOption{v, hoursText(v)})
	}
	return in
}

func hoursText(hours string) string {
	return orElse(strings.Replace(hours, "-", " to ", 1), "Off")
}

var connectsText = map[string]string{"tcp": "TCP", "utp": "uTP", "both": "TCP and uTP", "": "Nothing"}

// connectsOff is which are turned off for each choice: TCP and uTP.
var connectsOff = map[string][2]bool{"both": {false, false}, "tcp": {false, true}, "utp": {true, false}}

// connectsInput has the choices that the file leaves.
func (s *setup) connectsInput(t *config.TorrentGlobal) *setupInput {
	in := &setupInput{Name: connectsField, Label: "Connects by", Value: connectsBy(t)}
	for _, v := range []string{"both", "tcp", "utp"} {
		off := connectsOff[v]
		if s.ch.Fixed(tcpKey) && off[0] != t.DisableTCP || s.ch.Fixed(utpKey) && off[1] != t.DisableUTP {
			continue
		}
		in.Options = append(in.Options, setupOption{v, connectsText[v]})
	}
	return in
}

func connectsBy(t *config.TorrentGlobal) string {
	switch {
	case t.DisableTCP && t.DisableUTP:
		return ""
	case t.DisableTCP:
		return "utp"
	case t.DisableUTP:
		return "tcp"
	}
	return "both"
}

func (s *setup) streamedFrom() string {
	if s.conf.Fuse == nil || s.conf.Fuse.Path == "" {
		return "Not mounted"
	}
	return s.conf.Fuse.Path
}

func logDetail(debug bool) *setupInput {
	return &setupInput{
		Name: "log.debug", Label: "Log detail", Value: strconv.FormatBool(debug),
		Options: []setupOption{{"false", "Normal"}, {"true", "Everything"}},
	}
}

// logFileSize is what a log file grows to, in MB, for which 0 is 100.
func logFileSize(l *config.Log) int {
	if l.MaxSize == 0 {
		return 100
	}
	return l.MaxSize
}

// slowerInputs are the slower speeds that can be changed.
func (s *setup) slowerInputs(t *config.TorrentGlobal, typed map[string]string) (inputs []setupInput) {
	for _, r := range []setupRow{
		s.row("", "", pick(slowerDownKey, "Download", t.SlowerDownloadLimit, sameOr, slowerSpeeds...), typed),
		s.row("", "", pick(slowerUpKey, "Upload", t.SlowerUploadLimit, sameOr, slowerSpeeds...), typed),
	} {
		if r.Input != nil {
			inputs = append(inputs, *r.Input)
		}
	}
	return inputs
}

func (s *setup) slowerButton(t *config.TorrentGlobal, typed map[string]string) *slowerButton {
	on, inputs := s.speed.Slower(), s.slowerInputs(t, typed)
	if !on && len(inputs) > 0 {
		return &slowerButton{Inputs: inputs}
	}
	if t.SlowerDownloadLimit == 0 && t.SlowerUploadLimit == 0 && !on {
		return nil
	}
	if on {
		return &slowerButton{On: true, Question: "Go back to the usual speeds?"}
	}
	var to []string
	if n := t.SlowerDownloadLimit; n > 0 {
		to = append(to, speedText(n)+" down")
	}
	if n := t.SlowerUploadLimit; n > 0 {
		to = append(to, speedText(n)+" up")
	}
	q := "Slow down to " + strings.Join(to, " and ") + "? That goes for what's played too."
	return &slowerButton{Question: q}
}

func orElse(text, other string) string {
	if text == "" {
		return other
	}
	return text
}

func onText(on bool) string {
	if on {
		return "On"
	}
	return "Off"
}

// speedText is a limit in KB a second.
func speedText(kb int64) string {
	switch {
	case kb == 0:
		return "No limit"
	case kb%1024 == 0:
		return fmt.Sprintf("%d MiB/s", kb/1024)
	}
	return fmt.Sprintf("%d KiB/s", kb)
}

// sameOr is a slower limit, where 0 keeps the usual one.
func sameOr(kb int64) string {
	if kb == 0 {
		return "As usual"
	}
	return speedText(kb)
}

func connectionsText(n int64) string { return fmt.Sprintf("%d a torrent", n) }
func plainText(n int64) string       { return strconv.FormatInt(n, 10) }
func sizeOrNone(mb int64) string     { return sizeText(mb, "None") }
func sizeOrAny(mb int64) string      { return sizeText(mb, "No limit") }
func afterText(n int64) string       { return "After " + secondsText(n) }

// sizeText is a size in MB, where less than 0 has a meaning of its own.
func sizeText(mb int64, none string) string {
	switch {
	case mb < 0:
		return none
	case mb > 0 && mb%1024 == 0:
		return fmt.Sprintf("%d GiB", mb/1024)
	}
	return fmt.Sprintf("%d MiB", mb)
}

func percentText(n int64) string {
	if n < 0 {
		return "Off"
	}
	return fmt.Sprintf("%d%%", n)
}

func filesText(n int64) string {
	if n == 0 {
		return "All"
	}
	return plainText(n)
}

func daysText(n int64) string {
	if n == 0 {
		return "Always"
	}
	return countOf(int(n), "day")
}

func secondsText(n int64) string {
	if n > 0 && n%60 == 0 {
		return countOf(int(n/60), "minute")
	}
	return countOf(int(n), "second")
}

func (s *setup) show(c *gin.Context) { render(c, http.StatusOK, setupView(s.page(nil))) }

// inputs are all those on the page, and those of the dialog, which another page may still have open.
func (s *setup) inputs() (all []setupInput) {
	p := s.page(nil)
	for _, card := range p.Cards {
		for _, r := range card.Rows {
			if r.Input != nil {
				all = append(all, *r.Input)
			}
		}
	}
	if t := s.ch.Now().Torrent; t != nil {
		all = append(all, s.slowerInputs(t, nil)...)
	}
	return all
}

// changes are the settings in the form that were changed there, and aren't that already. typed is what was picked.
func (s *setup) changes(c *gin.Context) (typed, changes map[string]string) {
	typed, changes = map[string]string{}, map[string]string{}
	for _, in := range s.inputs() {
		v, sent := c.GetPostForm(in.Name)
		if !sent {
			continue
		}
		v = strings.TrimSpace(v)
		if was, sent := c.GetPostForm("was:" + in.Name); v == in.Value || sent && v == was {
			continue
		}
		typed[in.Name] = v
		switch {
		case in.Name == connectsField:
			if off, ok := connectsOff[v]; ok {
				changes[tcpKey], changes[utpKey] = strconv.FormatBool(off[0]), strconv.FormatBool(off[1])
			}
		case in.Name == uploadField && v == "off":
			changes[seedKey] = "false"
		case in.Name == uploadField:
			changes[seedKey], changes[uploadKey] = "true", v
		default:
			changes[in.Name] = v
		}
	}
	for _, two := range []string{tcpKey, utpKey, seedKey, uploadKey} {
		if s.ch.Fixed(two) {
			delete(changes, two)
		}
	}
	return typed, changes
}

// change saves what the form changes, or answers with why it can't.
func (s *setup) change(c *gin.Context) bool {
	typed, changes := s.changes(c)
	if len(changes) == 0 {
		return true
	}
	if err := s.ch.Change(changes); err != nil {
		p := s.page(typed)
		p.Error = "Nothing was saved. " + s.problem(err)
		render(c, http.StatusUnprocessableEntity, setupBody(p))
		return false
	}
	return true
}

func (s *setup) save(c *gin.Context) {
	if s.change(c) {
		s.done(c, "Saved.")
	}
}

// problem is why settings couldn't be saved, by the names the page has for them.
func (s *setup) problem(err error) string {
	bad := (*config.SettingError)(nil)
	if !errors.As(err, &bad) {
		log.Error().Err(err).Msg("problem saving the settings")
		return sentence(err)
	}
	name := bad.Key
	for _, in := range s.inputs() {
		if in.Name == bad.Key || in.Name == uploadField && bad.Key == uploadKey {
			name = in.Label
		}
	}
	return name + ": " + bad.Err.Error() + "."
}

func (s *setup) done(c *gin.Context, message string) {
	triggerEvents(c, map[string]any{"toast": toast{Level: "success", Message: message}})
	render(c, http.StatusOK, setupBody(s.page(nil)))
}

// pause pauses everything, or goes on with it. on is sent, rather than switched, so that two pages agree.
func (s *setup) pause(c *gin.Context) {
	change, message := s.svc.Resume, "Resumed."
	if c.PostForm("on") == "true" {
		change, message = s.svc.Pause, "Paused."
	}
	if err := change([]string{"all"}); err != nil {
		log.Error().Err(err).Msg("problem pausing everything, or going on with it")
		c.String(http.StatusInternalServerError, "That didn't work: "+err.Error())
		return
	}
	s.done(c, message)
}

// slower turns the slower speeds on or off, or only saves which they are when it isn't told to.
func (s *setup) slower(c *gin.Context) {
	if !s.change(c) {
		return
	}
	switch c.PostForm("on") {
	case "true":
		if t := s.ch.Now().Torrent; t.SlowerDownloadLimit == 0 && t.SlowerUploadLimit == 0 {
			p := s.page(nil)
			p.Error = "Pick a slower speed first."
			render(c, http.StatusUnprocessableEntity, setupBody(p))
			return
		}
		s.speed.SetSlower(true)
		s.done(c, "Slowed down.")
	case "false":
		s.speed.SetSlower(false)
		s.done(c, "Back to the usual speeds.")
	default:
		s.done(c, "Saved.")
	}
}
