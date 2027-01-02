package testenv

import (
	"bytes"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"testing"
	"time"

	atorrent "github.com/anacrolix/torrent"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

func (e *keepEnv) ok(action string, pairs ...string) {
	e.t.Helper()
	form := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		form.Set(pairs[i], pairs[i+1])
	}
	status, body := e.post(action, form)
	require.Equal(e.t, http.StatusOK, status, body)
}

// Paused as an app asks for it: it stops being saved, over a restart too, can still be played, and never looks failed
// or like one that may be removed.
func TestSaveRoute_PausesOverARestart(t *testing.T) {
	e := newSaveEnv(t)
	e.speed = 2 << 20
	e.start()
	streamed := e.add("Low Tide", []PackFile{{Path: []string{"film.mkv"}, Content: randomContent(202, 1<<20)}})
	e.waitState(streamed, "uploading")
	hash, film := e.film(saveRoute, "Signal Hill", 201, 12<<20)
	e.waitState(hash, "downloading")
	e.ok("pause", "hashes", hash+"|"+streamed)
	e.waitState(hash, "pausedDL")
	still := func() {
		t.Helper()
		// what was asked for before may still come
		time.Sleep(time.Second)
		done := e.info(hash).Completed
		for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			i := e.info(hash)
			require.Equal(t, "pausedDL", i.State)
			require.InDelta(t, -2, i.RatioLimit, 0)
			require.Equal(t, done, i.Completed)
			i = e.info(streamed)
			require.Equal(t, "pausedUP", i.State)
			require.InDelta(t, -2, i.RatioLimit, 0)
		}
		require.Less(t, done, int64(len(film)))
	}
	still()
	e.stop()
	e.start()
	e.connect(hash)
	e.connect(streamed)
	e.waitState(hash, "pausedDL")
	e.waitState(streamed, "pausedUP")
	still()
	e.requireStreamsFrom(path.Join("/", keepRoute, "Low Tide", "film.mkv"), randomContent(202, 1<<20))

	e.ok("resume", "hashes", "all")
	require.Equal(t, "uploading", e.info(streamed).State)
	e.waitState(hash, "pausedUP")
	e.requireFile("done/Signal Hill/film.mkv", film)
}

// One at a time, and then more.
func TestSaveRoute_SavesAsManyAtOnceAsSet(t *testing.T) {
	e := newSaveEnv(t)
	e.speed = 1 << 20
	e.start()
	e.app.Service.SetKeepLimits(dtorrent.KeepLimits{AtOnce: 1})
	for n, name := range []string{"Signal Hill", "Low Tide", "Northbound"} {
		e.film(saveRoute, name, uint64(210+n), 20<<20)
	}
	running := func() (n int) {
		for _, k := range e.app.Service.Keeps() {
			if k.State == dtorrent.KeepSaving && !k.Waiting {
				n++
			}
		}
		return n
	}
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		// one that was just added isn't among them yet
		require.LessOrEqual(t, running(), 1)
	}
	require.Equal(t, 1, running())
	e.app.Service.SetKeepLimits(dtorrent.KeepLimits{AtOnce: 2})
	require.Eventually(t, func() bool { return running() == 2 }, 10*time.Second, 20*time.Millisecond)
}

// Someone watches what's all here already, so never runs short, while another is saved. Without streams first that
// goes on, a piece at a time; with it, nothing comes until they stop.
func TestSaveStream_StreamsComeFirst(t *testing.T) {
	for _, first := range []bool{false, true} {
		t.Run("first "+strconv.FormatBool(first), func(t *testing.T) {
			e := newKeepEnv(t)
			e.cache = 64 << 20
			e.speed = 16 << 20
			e.start()
			e.app.Service.SetKeepLimits(dtorrent.KeepLimits{AtOnce: 3, StreamsFirst: first})
			film := randomContent(221, 12<<20)
			e.add("Signal Hill", []PackFile{{Path: []string{"film.mkv"}, Content: film}})
			other := randomContent(222, 40<<20)
			saved := e.add("Low Tide", []PackFile{{Path: []string{"E01.mkv"}, Content: other}})

			f, err := e.app.FS.Open(path.Join("/", keepRoute, "Signal Hill", "film.mkv"))
			require.NoError(t, err)
			defer f.Close()
			b := make([]byte, 128<<10)
			e.requireStreams("Signal Hill/film.mkv", film)
			_, err = f.ReadAt(b, 0)
			require.NoError(t, err)
			require.Eventually(t, func() bool { playing, _ := dfs.Playback(); return playing }, 5*time.Second, 10*time.Millisecond)
			e.setLocation(saved, e.folder)
			before := fetched(dfs.ReasonKeep)
			for off := 0; off < len(film); off += len(b) {
				n, err := f.ReadAt(b, int64(off))
				require.True(t, n == len(b) || err == nil, "%v", err)
				require.True(t, bytes.Equal(b[:n], film[off:off+n]))
				time.Sleep(50 * time.Millisecond)
			}
			got := fetched(dfs.ReasonKeep) - before
			t.Logf("%d KiB saved during play", got>>10)
			if !first {
				require.Positive(t, got, "there's nothing to hold back")
				return
			}
			require.Zero(t, got)
			require.Less(t, e.info(saved).Progress, 1.0)
			require.True(t, e.app.Service.Keeps()[saved].Yielding, "it doesn't say that it waits")
			// and it goes on once they've stopped
			require.NoError(t, f.Close())
			e.waitState(saved, "uploading")
			require.False(t, e.app.Service.Keeps()[saved].Yielding)
			e.requireFile("Low Tide/E01.mkv", other)
		})
	}
}

// The limits hold for what really comes over the line, and change while it does.
func TestSaveRoute_KeepsToTheSpeedLimits(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	client, err := e.app.HTTPClient()
	require.NoError(t, err)
	transfer := func(action string, form url.Values) {
		t.Helper()
		resp, err := client.PostForm("http://"+e.app.HTTPAddr+"/api/v2/transfer/"+action, form)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	const limit = 2 << 20
	transfer("setDownloadLimit", url.Values{"limit": {"65536"}})
	transfer("toggleSpeedLimitsMode", nil)
	transfer("setDownloadLimit", url.Values{"limit": {strconv.Itoa(limit)}})
	start := time.Now()
	const size = 12 << 20
	hash, film := e.film(saveRoute, "Signal Hill", 231, size)
	e.waitState(hash, "pausedUP")
	took := time.Since(start)
	t.Logf("took %v", took)
	// but for the megabyte that comes at once
	require.Greater(t, took, time.Duration(float64(size-(2<<20))/limit*float64(time.Second)))
	require.Less(t, took, 30*time.Second, "the usual limit isn't in force")
	e.requireFile("done/Signal Hill/film.mkv", film)
}

// Two are saved at once. One has large pieces that come slowly, and the other mustn't wait for them.
func TestSaveRoute_ASlowOneDoesNotHoldUpOthers(t *testing.T) {
	e := newKeepEnv(t)
	e.cache = 2 << 30 // or less would be asked for at once
	e.start()
	slow, err := NewSeeder(func(c *atorrent.ClientConfig) { c.UploadRateLimiter = rate.NewLimiter(1<<20, 1<<20) })
	require.NoError(t, err)
	t.Cleanup(slow.Stop)
	mi, err := slow.AddPack("Low Tide", []PackFile{{Path: []string{"E01.mkv"}, Content: randomContent(231, 80<<20)}}, 16<<20)
	require.NoError(t, err)
	require.NoError(t, e.app.Service.AddTorrentMetaInfo(keepRoute, &mi))
	first := mi.HashInfoBytes().HexString()
	quick := e.seeder
	e.seeder = slow
	e.connect(first)
	e.seeder = quick
	content := randomContent(232, 16<<20)
	second := e.add("Signal Hill", []PackFile{{Path: []string{"E01.mkv"}, Content: content}})

	e.setLocation(first, e.folder)
	require.Eventually(t, func() bool {
		tm, ok := e.app.Service.Torrent(first)
		if !ok {
			return false
		}
		st := tm.Stats()
		return st.BytesReadData.Int64() > 1<<20
	}, 20*time.Second, 20*time.Millisecond, "the slow one never starts")
	e.setLocation(second, e.folder)
	e.waitState(second, "uploading")
	e.requireFile("Signal Hill/E01.mkv", content)
	require.Less(t, e.info(first).Progress, 1.0, "the slow one has to be going on for this to show anything")
}
