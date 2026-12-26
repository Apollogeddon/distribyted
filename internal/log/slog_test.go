package log

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anacrolix/log"
	"github.com/anacrolix/torrent/types/infohash"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func lastLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	var m map[string]any
	require.NoError(t, json.Unmarshal(lines[len(lines)-1], &m))
	return m
}

// Each slog level lands at the zerolog level the Torrent handler gives the analog one.
func TestSlog_Levels(t *testing.T) {
	// zerolog drops events below its process-wide level, which other tests here raise
	old := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(old) })

	cases := []struct {
		level     slog.Level
		zerolog   string
		errorType string
	}{
		{slog.LevelDebug, "debug", ""},
		{slog.LevelInfo, "debug", "info"},
		{slog.LevelWarn, "warn", ""},
		{slog.LevelError, "warn", "error"},
		{slog.LevelError + 1, "warn", "critical"},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		slog.New(&Slog{L: zerolog.New(&buf)}).Log(context.Background(), c.level, "msg")
		m := lastLine(t, &buf)
		require.Equal(t, c.zerolog, m["level"], c.level.String())
		if c.errorType == "" {
			require.NotContains(t, m, "error-type")
		} else {
			require.Equal(t, c.errorType, m["error-type"], c.level.String())
		}
	}
}

// Attributes, including those added with WithAttrs and under a group, are kept by key.
func TestSlog_Attrs(t *testing.T) {
	var buf bytes.Buffer
	l := slog.New(&Slog{L: zerolog.New(&buf)}).With("torrent", "abc").WithGroup("peer")
	l.Warn("peer dropped", "addr", "1.2.3.4")
	m := lastLine(t, &buf)
	require.Equal(t, "peer dropped", m["message"])
	require.Equal(t, map[string]any{"torrent": "abc", "peer.addr": "1.2.3.4"}, m["attrs"])
}

// The torrent client bridges its analog Logger through Slogger; a critical message must log,
// not panic as anacrolix/log's own slog handler did (slog.LevelError+1).
func TestSlog_AnalogCriticalThroughBridge(t *testing.T) {
	var buf bytes.Buffer
	al := log.NewLogger()
	al.SetHandlers(log.SlogHandlerAsHandler{SlogHandler: &Slog{L: zerolog.New(&buf)}})
	require.NotPanics(t, func() { al.Levelf(log.Critical, "write chunk: %s", "disk full") })
	m := lastLine(t, &buf)
	require.Equal(t, "critical", m["error-type"])
	require.Equal(t, "write chunk: disk full", m["message"])
}

// Debug output is dropped when the logger's level is above it.
func TestSlog_Enabled(t *testing.T) {
	h := &Slog{L: zerolog.New(nil).Level(zerolog.WarnLevel)}
	require.False(t, h.Enabled(context.Background(), slog.LevelInfo))
	require.True(t, h.Enabled(context.Background(), slog.LevelWarn))
}

// syncBuffer is written by the limiter's timers as well as the test.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

// take returns the lines logged since the last call.
func (s *syncBuffer) take(t *testing.T) []map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	for l := range bytes.Lines(s.b.Bytes()) {
		var m map[string]any
		require.NoError(t, json.Unmarshal(l, &m))
		out = append(out, m)
	}
	s.b.Reset()
	return out
}

// torrentLogger adds the group anacrolix/torrent's Torrent.processSlogGroupInput does.
func torrentLogger(l *slog.Logger, name any, ih byte) *slog.Logger {
	return l.With(slog.Group("torrent", "name", name, "ih", infohash.T{ih}))
}

func (l *repeats) held() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen)
}

const readFailed = "initial read failed"

func TestSlog_RepeatedReadFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf syncBuffer
		h := NewSlog(zerolog.New(&buf))
		l := torrentLogger(slog.New(h), nil, 1)

		l.Error(readFailed, "err", io.EOF)
		got := buf.take(t)
		require.Len(t, got, 1, "the first is logged at once")
		require.NotContains(t, got[0], "left_out")

		// once its metadata arrives the torrent has a name, and is still the same one
		l = torrentLogger(slog.New(h), "Sintel", 1)
		for range 100 {
			l.Error(readFailed, "err", io.EOF)
		}
		require.Empty(t, buf.take(t))

		time.Sleep(repeatEvery)
		synctest.Wait()
		got = buf.take(t)
		require.Len(t, got, 1)
		require.Equal(t, readFailed, got[0]["message"])
		require.EqualValues(t, 99, got[0]["left_out"])
		require.Contains(t, got[0]["attrs"].(map[string]any)["torrent"], "Sintel")

		// a single repeat is logged in full, with nothing left out
		l.Error(readFailed, "err", io.EOF)
		time.Sleep(repeatEvery)
		synctest.Wait()
		got = buf.take(t)
		require.Len(t, got, 1)
		require.NotContains(t, got[0], "left_out")

		// quiet for a while: forgotten, so the next is a first again
		time.Sleep(repeatEvery)
		synctest.Wait()
		require.Zero(t, h.repeats.held())
		require.Empty(t, buf.take(t))
		l.Error(readFailed, "err", io.EOF)
		require.Len(t, buf.take(t), 1)
	})
}

func TestSlog_OnlyRepeatsAreHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf syncBuffer
		l := slog.New(NewSlog(zerolog.New(&buf)))
		one, two := torrentLogger(l, "a", 1), torrentLogger(l, "b", 2)
		missing := func(piece string) error {
			return fmt.Errorf("opening reader: %w", &fs.PathError{Op: "open", Path: "/cache/" + piece, Err: fs.ErrNotExist})
		}

		one.Error(readFailed, "err", io.EOF)
		two.Error(readFailed, "err", io.EOF)
		one.Error("read failed after reader reset", "err", io.EOF)
		one.Error("read failed after completion resync", "err", io.EOF)
		one.Error(readFailed, "err", io.ErrUnexpectedEOF)
		one.Error(readFailed, "err", missing("aa"))
		require.Len(t, buf.take(t), 6, "another torrent, message or error is a first of its own")

		one.Error(readFailed, "err", missing("bb"))
		require.Empty(t, buf.take(t), "the same failure on the next piece is a repeat")

		for range 3 {
			one.Error("error marking piece complete", "err", io.EOF)
			l.Error(readFailed, "err", io.EOF)
		}
		require.Len(t, buf.take(t), 6, "other messages, and those of no torrent, all show")
	})
}

func TestSlog_RepeatsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf syncBuffer
		h := NewSlog(zerolog.New(&buf))
		l := torrentLogger(slog.New(h), "a", 1)
		for i := range maxRepeats + 10 {
			l.Error(readFailed, "err", fmt.Errorf("error %d", i))
		}
		require.Equal(t, maxRepeats, h.repeats.held())
		require.Len(t, buf.take(t), maxRepeats+10)
		time.Sleep(repeatEvery)
		synctest.Wait()
		require.Zero(t, h.repeats.held())
	})
}

func TestSlog_RepeatsConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf syncBuffer
		h := NewSlog(zerolog.New(&buf))
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				l := torrentLogger(slog.New(h), "a", 1)
				for range 500 {
					l.Error(readFailed, "err", io.EOF)
					time.Sleep(time.Second)
				}
			})
		}
		wg.Wait()
		time.Sleep(2 * repeatEvery)
		synctest.Wait()

		// every message is either a line or counted by one
		lines, total := buf.take(t), 0
		for _, m := range lines {
			total++
			if n, ok := m["left_out"].(float64); ok {
				total += int(n)
			}
		}
		require.Equal(t, 8*500, total)
		require.LessOrEqual(t, len(lines), 10)
		require.Zero(t, h.repeats.held())
	})
}
