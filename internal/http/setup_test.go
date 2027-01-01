package http

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/config"
	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

type setupEnv struct {
	http.Handler
	t     *testing.T
	ch    *config.Handler
	speed *dtorrent.Speed
	svc   *mockTorrentService
}

// newSetupEnv has the settings of a file, whose torrent section goes on with torrentPart.
func newSetupEnv(t *testing.T, torrentPart, rest string) *setupEnv {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(p, []byte("torrent:\n  metadata_folder: "+filepath.ToSlash(dir)+"\n"+torrentPart+"http:\n  disable_auth: true\n"+rest), 0o600))
	e := &setupEnv{t: t, ch: config.NewHandler(p), speed: dtorrent.NewSpeed(""), svc: &mockTorrentService{}}
	conf, err := e.ch.Get()
	require.NoError(t, err)
	e.speed.Set(conf.Torrent)
	e.ch.OnChange(func(r *config.Root) { e.speed.Set(r.Torrent) })
	e.Handler, err = NewHandler(nil, dtorrent.NewStats(), e.svc, e.ch, nil, nil, "", conf, "/mount", nil, WithSpeed(e.speed))
	require.NoError(t, err)
	return e
}

func (e *setupEnv) get(path string) string {
	e.t.Helper()
	w := send(e, http.MethodGet, path, "", "")
	require.Equal(e.t, http.StatusOK, w.Code)
	return w.Body.String()
}

func (e *setupEnv) json(path string) map[string]any {
	e.t.Helper()
	var out map[string]any
	require.NoError(e.t, json.Unmarshal([]byte(e.get(path)), &out))
	return out
}

// post sends a form and returns the status.
func (e *setupEnv) post(path string, pairs ...string) int {
	v := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		v.Set(pairs[i], pairs[i+1])
	}
	return sendForm(e, path, v).Code
}

func TestQBit_Limits(t *testing.T) {
	const api = "/api/v2/transfer/"
	e := newSetupEnv(t, "  slower_download_limit: 100\n", "")
	require.Equal(t, "0", e.get(api+"downloadLimit"))
	require.Equal(t, http.StatusOK, e.post(api+"setDownloadLimit", "limit", "1048577"))
	require.Equal(t, int64(1025), e.ch.Now().Torrent.DownloadLimit)
	require.Equal(t, "1049600", e.get(api+"downloadLimit"))
	require.Equal(t, http.StatusOK, e.post(api+"setUploadLimit", "limit", "2048"))
	require.Equal(t, http.StatusBadRequest, e.post(api+"setUploadLimit", "limit", "x"))
	require.Equal(t, http.StatusBadRequest, e.post(api+"setUploadLimit", "limit", "9223372036854775807"))

	// with the slower speeds on, they're the slower limits, one of which the file sets
	require.Equal(t, "0", e.get(api+"speedLimitsMode"))
	require.Equal(t, http.StatusOK, e.post(api+"toggleSpeedLimitsMode"))
	require.Equal(t, "1", e.get(api+"speedLimitsMode"))
	require.Equal(t, "102400", e.get(api+"downloadLimit"))
	require.Equal(t, http.StatusConflict, e.post(api+"setDownloadLimit", "limit", "4096"))
	require.Equal(t, http.StatusOK, e.post(api+"setDownloadLimit", "limit", "102400"), "it is so already")
	require.Equal(t, http.StatusOK, e.post(api+"setUploadLimit", "limit", "1024"))
	require.Equal(t, int64(1), e.ch.Now().Torrent.SlowerUploadLimit)
	require.Equal(t, int64(2), e.ch.Now().Torrent.UploadLimit)

	for _, state := range []map[string]any{e.json(api + "info"), e.json("/api/v2/sync/maindata")["server_state"].(map[string]any)} {
		require.Equal(t, []any{102400.0, 1024.0, true}, []any{state["dl_rate_limit"], state["up_rate_limit"], state["use_alt_speed_limits"]})
	}
	require.Equal(t, http.StatusOK, e.post(api+"setSpeedLimitsMode", "mode", "0"))
	require.False(t, e.speed.Slower())
	require.Equal(t, http.StatusBadRequest, e.post(api+"setSpeedLimitsMode", "mode", "2"))
}

func TestQBit_Preferences(t *testing.T) {
	const get, set = "/api/v2/app/preferences", "/api/v2/app/setPreferences"
	e := newSetupEnv(t, "  upload_limit: 10\n  max_conns_per_torrent: 40\n", "")
	p := e.json(get)
	require.Equal(t, []any{0.0, 10240.0, false, 8.0, 20.0, 40.0}, []any{
		p["dl_limit"], p["up_limit"], p["scheduler_enabled"], p["schedule_from_hour"], p["schedule_to_hour"], p["max_connects_per_torrent"],
	})

	// all of it sent back, as some apps do, with one change
	p["dl_limit"] = 5 << 20
	b, err := json.Marshal(p)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, e.post(set, "json", string(b)))
	require.Equal(t, int64(5<<10), e.ch.Now().Torrent.DownloadLimit)

	require.Equal(t, http.StatusConflict, e.post(set, "json", `{"up_limit": 1024, "alt_dl_limit": 1024}`))
	require.Zero(t, e.ch.Now().Torrent.SlowerDownloadLimit, "all of it or none")
	require.Equal(t, http.StatusOK, e.post(set, "json", `{"scheduler_enabled": true, "schedule_from_hour": 22, "schedule_from_min": 30}`))
	require.Equal(t, "22:30-20:00", e.ch.Now().Torrent.SlowerHours)
	require.Equal(t, 30.0, e.json(get)["schedule_from_min"])
	require.Equal(t, http.StatusOK, e.post(set, "json", `{"scheduler_enabled": false}`))
	require.Empty(t, e.ch.Now().Torrent.SlowerHours)

	require.Equal(t, http.StatusOK, e.post(set), "nothing")
	require.Equal(t, http.StatusOK, e.post(set, "json", `{"locale": "en"}`), "not one of these")
	for _, bad := range []string{
		"{", "[]", `{"dl_limit": "5"}`, `{"scheduler_enabled": 1}`, `{"scheduler_enabled": true, "scheduler_days": 3}`,
		`{"scheduler_enabled": true, "schedule_to_hour": 24}`, `{"scheduler_enabled": true, "schedule_to_hour": 8}`, `{"dl_limit": 1e300}`,
	} {
		require.Equal(t, http.StatusBadRequest, e.post(set, "json", bad), bad)
	}
}

func TestQBit_PauseAndResume(t *testing.T) {
	e := newSetupEnv(t, "", "")
	require.Equal(t, http.StatusOK, e.post("/api/v2/torrents/pause", "hashes", "AB|cd|"))
	require.Equal(t, http.StatusOK, e.post("/api/v2/torrents/stop", "hashes", "all"))
	require.Equal(t, []string{"ab", "cd", "all"}, e.svc.paused)
	require.Equal(t, http.StatusOK, e.post("/api/v2/torrents/resume", "hashes", "ab"))
	require.Equal(t, http.StatusOK, e.post("/api/v2/torrents/start", "hashes", "all"))
	require.Equal(t, []string{"ab", "all"}, e.svc.resumed)
	require.Equal(t, http.StatusBadRequest, e.post("/api/v2/torrents/pause"))
	e.svc.pauseErr = errors.New("the disk is full")
	require.Equal(t, http.StatusInternalServerError, e.post("/api/v2/torrents/pause", "hashes", "all"))
}

// Radarr and Sonarr take error as failed, and remove one that's pausedUP with its limit for seeding reached.
func TestQBit_PausedIsNeitherFailedNorRemovable(t *testing.T) {
	film := sizedTorrent(1, 0)
	hash := film.hash.HexString()
	for name, c := range map[string]struct {
		keep  *dtorrent.Kept
		state string
	}{
		"streamed":     {nil, "pausedUP"},
		"being saved":  {&dtorrent.Kept{ByRoute: true, State: dtorrent.KeepSaving, Size: 10, Done: 4, Paused: true}, "pausedDL"},
		"stopped":      {&dtorrent.Kept{ByRoute: true, State: dtorrent.KeepFailed, Size: 10, Done: 4, Problem: "x", Paused: true}, "pausedDL"},
		"saved":        {&dtorrent.Kept{ByRoute: true, State: dtorrent.KeepDone, Size: 10, Done: 10}, "pausedUP"},
		"all but done": {&dtorrent.Kept{ByRoute: true, State: dtorrent.KeepSaving, Size: 10, Done: 9, Paused: true}, "pausedDL"},
	} {
		keeps := map[string]dtorrent.Kept{}
		if c.keep != nil {
			c.keep.Routes = []string{"films"}
			keeps[hash] = *c.keep
		}
		q := newQBitTorrent(film, &dtorrent.TorrentStats{Hash: hash, Paused: true}, "films", "/mount", keeps)
		require.Equal(t, c.state, q.State, name)
		require.InDelta(t, -2, q.RatioLimit, 0, name)
		require.Equal(t, c.state == "pausedDL", qBitFilterMatches("downloading", q.State), name)
		require.True(t, qBitFilterMatches("paused", q.State), name)
		require.Equal(t, c.state != "pausedDL", qBitFilterMatches("resumed", q.State), name)
	}
}

func TestSetup_Changes(t *testing.T) {
	e := newSetupEnv(t, "  save_at_once: 2\n  save_folders: ["+filepath.ToSlash(t.TempDir())+"]\n", "routes:\n  - {name: films}\n")
	page := e.get("/setup")
	require.Contains(t, page, `name="torrent.download_limit"`)
	require.NotContains(t, page, `name="torrent.save_at_once"`)
	require.Contains(t, page, "Slow down?")
	require.Contains(t, page, "films")

	form := []string{
		"torrent.download_limit", "500", "upload", "1024", "connects", "tcp", "torrent.slower_hours", "22:00-07:00", "log.max_age", "0",
		"torrent.save_at_once", "9", "http.pass", "x", // not on the page
	}
	require.Equal(t, http.StatusOK, e.post("/setup", form...))
	now := e.ch.Now().Torrent
	require.Equal(t, []any{int64(500), int64(1024), true, true, false, "22:00-07:00", 2}, []any{
		now.DownloadLimit, now.UploadLimit, now.Seed, now.DisableUTP, now.DisableTCP, now.SlowerHours, now.SaveAtOnce,
	})
	page = e.get("/setup")
	for _, want := range []string{"After a restart", ">500 KiB/s</option>", ">22:00 to 07:00</option>", `value="1024" selected>1 MiB/s`} {
		require.Contains(t, page, want, "what isn't among the usual choices is there as well")
	}
	require.Equal(t, http.StatusOK, e.post("/setup", "upload", "off"))
	require.False(t, e.ch.Now().Torrent.Seed)

	w := sendForm(e, "/setup", url.Values{"torrent.download_limit": {"-7"}, "upload": {"2048"}})
	require.Equal(t, http.StatusUnprocessableEntity, w.Code)
	require.Contains(t, w.Body.String(), "Nothing was saved. Download: the lowest it can be is 0.")
	require.Contains(t, w.Body.String(), `value="2048" selected`, "what was picked stays")
	require.False(t, e.ch.Now().Torrent.Seed)
	require.Equal(t, http.StatusOK, e.post("/setup", "torrent.slower_hours", ""))
	require.Empty(t, e.ch.Now().Torrent.SlowerHours)
}

// The slower speeds are picked where it's slowed down.
func TestSetup_Slower(t *testing.T) {
	e := newSetupEnv(t, "", "")
	w := sendForm(e, "/setup/slower", url.Values{"on": {"true"}, "torrent.slower_download_limit": {"0"}})
	require.Equal(t, http.StatusUnprocessableEntity, w.Code)
	require.Contains(t, w.Body.String(), "Pick a slower speed first.")
	require.Equal(t, http.StatusOK, e.post("/setup/slower", "torrent.slower_download_limit", "5120"))
	require.False(t, e.speed.Slower(), "it's only saved")
	require.Equal(t, http.StatusOK, e.post("/setup/slower", "on", "true", "torrent.slower_download_limit", "5120", "torrent.slower_upload_limit", "256"))
	require.True(t, e.speed.Slower())
	require.Equal(t, int64(256), e.ch.Now().Torrent.SlowerUploadLimit)
	require.Contains(t, e.get("/setup"), "Go back to the usual speeds?")

	// with both in the file there's nothing to pick
	e = newSetupEnv(t, "  slower_download_limit: 5120\n  slower_upload_limit: 256\n", "  setup: view\n")
	page := e.get("/setup")
	require.Contains(t, page, "Slow down to 5 MiB/s down and 256 KiB/s up?")
	require.Contains(t, page, "256 KiB/s when slower")
	require.NotContains(t, page, "Slow down?")
}

func TestSetup_View(t *testing.T) {
	e := newSetupEnv(t, "  global_cache_size: 20480\n", "  setup: view\n")
	page := e.get("/setup")
	require.NotContains(t, page, "Save it")
	require.NotContains(t, page, "<select")
	require.Contains(t, page, "20 GiB")
	require.Equal(t, http.StatusOK, e.post("/setup", "torrent.download_limit", "5"))
	require.Zero(t, e.ch.Now().Torrent.DownloadLimit)
	require.Equal(t, http.StatusConflict, e.post("/api/v2/transfer/setDownloadLimit", "limit", "4096"))
	// whether the slower speeds are on is no setting
	require.Equal(t, http.StatusOK, e.post("/api/v2/transfer/toggleSpeedLimitsMode"))
	require.Contains(t, e.get("/setup"), "Go back to the usual speeds?")
}

func TestSetup_Actions(t *testing.T) {
	e := newSetupEnv(t, "  slower_download_limit: 50\n", "")
	require.Equal(t, http.StatusOK, e.post("/setup/pause", "on", "true"))
	require.Equal(t, []string{"all"}, e.svc.paused)
	require.Equal(t, http.StatusOK, e.post("/setup/pause", "on", "false"))
	require.Equal(t, []string{"all"}, e.svc.resumed)
	require.Equal(t, http.StatusOK, e.post("/setup/slower", "on", "true"))
	require.True(t, e.speed.Slower())
	require.Equal(t, http.StatusOK, e.post("/setup/slower", "on", "false"))
	require.False(t, e.speed.Slower())
	e.svc.pauseErr = errors.New("the disk is full")
	require.Equal(t, http.StatusInternalServerError, e.post("/setup/pause", "on", "true"))
}

// The file can set one of the two settings that a row stands for.
func TestSetup_RowsOfTwoSettings(t *testing.T) {
	e := newSetupEnv(t, "  seed: true\n  disable_tcp: false\n", "")
	page := e.get("/setup")
	require.NotContains(t, page, `<option value="off"`)
	require.Contains(t, page, `<option value="tcp"`)
	require.NotContains(t, page, `<option value="utp"`)
	require.Equal(t, http.StatusOK, e.post("/setup", "upload", "1024", "connects", "tcp"))
	require.Equal(t, int64(1024), e.ch.Now().Torrent.UploadLimit)
	require.True(t, e.ch.Now().Torrent.DisableUTP)

	e = newSetupEnv(t, "  upload_limit: 300\n  disable_tcp: true\n", "")
	page = e.get("/setup")
	require.NotContains(t, page, `name="connects"`, "nothing else is left")
	require.Contains(t, page, `<option value="300"`)
	require.NotContains(t, page, `<option value="0">No limit</option><option value="300"`)
	require.Equal(t, http.StatusOK, e.post("/setup", "upload", "300"))
	require.True(t, e.ch.Now().Torrent.Seed)

	e = newSetupEnv(t, "  seed: false\n", "")
	require.NotContains(t, e.get("/setup"), `name="upload"`)
}

// A page left open doesn't undo what was changed elsewhere.
func TestSetup_SavesOnlyWhatWasPicked(t *testing.T) {
	e := newSetupEnv(t, "", "")
	require.Contains(t, e.get("/setup"), `name="was:torrent.download_limit" value="0"`)
	require.Equal(t, http.StatusOK, e.post("/api/v2/transfer/setDownloadLimit", "limit", "5242880"))
	require.Equal(t, http.StatusOK, e.post("/setup", "was:torrent.download_limit", "0", "torrent.download_limit", "0",
		"was:log.debug", "false", "log.debug", "true"))
	require.Equal(t, int64(5120), e.ch.Now().Torrent.DownloadLimit)
	require.True(t, e.ch.Now().Log.Debug)

	// and the slower speeds count when it was slowed down elsewhere meanwhile
	e.speed.SetSlower(true)
	require.Equal(t, http.StatusOK, e.post("/setup/slower", "on", "true", "torrent.slower_download_limit", "512"))
	require.Equal(t, int64(512), e.ch.Now().Torrent.SlowerDownloadLimit)
}
