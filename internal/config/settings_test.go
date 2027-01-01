package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func settingsFrom(t *testing.T, dir, file string) *Handler {
	t.Helper()
	p := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(p, []byte("torrent:\n  metadata_folder: "+filepath.ToSlash(dir)+"\n"+file), 0o600))
	h := NewHandler(p)
	_, err := h.Get()
	require.NoError(t, err)
	return h
}

func TestSettings_TheFileWins(t *testing.T) {
	dir := t.TempDir()
	h := settingsFrom(t, dir, "  save_at_once: 2\nhttp:\n  user: \"0123\"\n")
	require.True(t, h.Fixed("torrent.save_at_once"))
	require.False(t, h.Fixed("torrent.download_limit"))
	for _, key := range []string{"http.pass", "http.setup", "torrent.metadata_folder", "torrent.save_folders", "routes", "nonsense"} {
		require.True(t, h.Fixed(key), key)
		require.ErrorIs(t, h.Change(map[string]string{key: "1"}), ErrFixed, key)
	}

	told := 0
	h.OnChange(func(r *Root) { told = int(r.Torrent.DownloadLimit) })
	require.ErrorIs(t, h.Change(map[string]string{"torrent.download_limit": "5", "torrent.save_at_once": "9"}), ErrFixed)
	require.Zero(t, h.Now().Torrent.DownloadLimit, "all of it or none")
	require.NoError(t, h.Change(map[string]string{"torrent.download_limit": "500", "torrent.slower_hours": "22:00-07:00", "log.debug": "true"}))
	require.Equal(t, 500, told)
	require.Zero(t, h.Started().Torrent.DownloadLimit)
	require.Zero(t, h.Now().Log.MaxBackups, "a log section has defaults that no section doesn't")

	// the next start has them, but for one that the file sets by then
	h = settingsFrom(t, dir, "  slower_hours: \"01:00-02:00\"\nhttp:\n  user: \"0123\"\n")
	require.Equal(t, int64(500), h.Now().Torrent.DownloadLimit)
	require.Equal(t, "01:00-02:00", h.Now().Torrent.SlowerHours)
	require.Equal(t, "0123", h.Now().HTTPGlobal.User)
	require.True(t, h.Now().Log.Debug)

	// with setup: view, nothing saved counts and nothing can be changed
	h = settingsFrom(t, dir, "http:\n  setup: view\n")
	require.Zero(t, h.Now().Torrent.DownloadLimit)
	require.ErrorIs(t, h.Change(map[string]string{"torrent.download_limit": "1"}), ErrFixed)
}

func TestSettings_TurnsDownWhatMakesNoSense(t *testing.T) {
	h := settingsFrom(t, t.TempDir(), "")
	for key, values := range map[string][]string{
		"torrent.download_limit":  {"-1", "fast", "", "99999999999999999999", "1073741825", "1.5"},
		"torrent.save_at_once":    {"0", "-1"},
		"torrent.save_space_left": {"0", "-2"},
		"torrent.seed":            {"yes", ""},
		"torrent.slower_hours":    {"22:00", "25:00-07:00", "07:00-07:00", "-"},
		// one line of YAML that would become more
		"log.max_age": {"1\ntorrent: {}"},
	} {
		for _, v := range values {
			bad := (*SettingError)(nil)
			require.ErrorAs(t, h.Change(map[string]string{key: v}), &bad, "%s: %q", key, v)
			require.Equal(t, key, bad.Key)
		}
	}
	require.NoFileExists(t, filepath.Join(filepath.Dir(h.p), savedName))
}

func TestSettings_StartsWithoutThoseItCantRead(t *testing.T) {
	for _, saved := range []string{"{", "torrent: 5\n", "torrent:\n  seed: maybe\n", "http:\n  pass: x\n"} {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, savedName), []byte(saved), 0o600))
		h := settingsFrom(t, dir, "")
		require.False(t, h.Now().Torrent.Seed)
		require.NotEqual(t, "x", h.Now().HTTPGlobal.Pass)
		require.NoError(t, h.Change(map[string]string{"torrent.seed": "true"}), saved)
		require.True(t, settingsFrom(t, dir, "").Now().Torrent.Seed)
	}
}

func TestSettings_DefaultsAreAsBefore(t *testing.T) {
	c := settingsFrom(t, t.TempDir(), "").Now().Torrent
	require.Equal(t, 3, c.SaveAtOnce)
	require.Equal(t, int64(1024), c.SaveSpaceLeft)
	require.False(t, c.StreamsFirst)
	require.Zero(t, c.DownloadLimit+c.UploadLimit+c.SlowerDownloadLimit+c.SlowerUploadLimit)
	require.Empty(t, c.SlowerHours)
}

func TestSettings_OfAConfigurationFromNoFile(t *testing.T) {
	conf := AddDefaults(&Root{})
	h := Of(conf)
	require.Same(t, conf, h.Now())
	require.ErrorIs(t, h.Change(map[string]string{"torrent.seed": "true"}), ErrFixed)
}

func TestHours(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 1, 1, h, m, 0, 0, time.UTC) }
	night, err := ParseHours(" 22:00 - 07:00 ")
	require.NoError(t, err)
	require.Equal(t, "22:00-07:00", night.String())
	require.Equal(t, []bool{false, true, true, true, false}, []bool{
		night.Has(at(21, 59)), night.Has(at(22, 0)), night.Has(at(0, 0)), night.Has(at(6, 59)), night.Has(at(7, 0)),
	})
	day, err := ParseHours("08:30-09:00")
	require.NoError(t, err)
	require.Equal(t, []bool{false, true, false}, []bool{day.Has(at(8, 29)), day.Has(at(8, 30)), day.Has(at(9, 0))})
	none, err := ParseHours("")
	require.NoError(t, err)
	require.False(t, none.Any())
	require.False(t, none.Has(at(0, 0)))
	require.Empty(t, none.String())
}

// One that no longer fits doesn't cost the others, now or at the next change.
func TestSettings_KeepsThoseThatFit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, savedName)
	const saved = "torrent:\n  seed: true\n  later: 1\n  save_at_once: 0\n  protected_cache_percent: 95\nlog: 5\n"
	require.NoError(t, os.WriteFile(path, []byte(saved), 0o600))
	h := settingsFrom(t, dir, "")
	require.True(t, h.Now().Torrent.Seed)
	require.Equal(t, 3, h.Now().Torrent.SaveAtOnce)
	require.NoError(t, h.Change(map[string]string{"torrent.download_limit": "5"}))
	now := settingsFrom(t, dir, "").Now().Torrent
	require.True(t, now.Seed)
	require.Equal(t, int64(5), now.DownloadLimit)
	old, err := os.ReadFile(path + ".old")
	require.NoError(t, err)
	require.Equal(t, saved, string(old))
}

func TestSettings_StartsWithoutAFileItCantOpen(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, savedName), 0o700))
	require.Error(t, settingsFrom(t, dir, "").Change(map[string]string{"torrent.seed": "true"}))
}

func TestSettings_LeavesAWayToConnect(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, settingsFrom(t, dir, "").Change(map[string]string{"torrent.disable_utp": "true"}))
	now := settingsFrom(t, dir, "  disable_tcp: true\n").Now().Torrent
	require.True(t, now.DisableTCP)
	require.False(t, now.DisableUTP)
	now = settingsFrom(t, dir, "  disable_tcp: true\n  disable_utp: true\n").Now().Torrent
	require.True(t, now.DisableTCP && now.DisableUTP, "the file's own word")
}

func TestSettings_AnEmptyLogSection(t *testing.T) {
	h := settingsFrom(t, t.TempDir(), "log:\n")
	require.NoError(t, h.Change(map[string]string{"log.debug": "true"}))
	require.Zero(t, h.Now().Log.MaxBackups+h.Now().Log.MaxSize)
}
