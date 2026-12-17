package log

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/anacrolix/log"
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
