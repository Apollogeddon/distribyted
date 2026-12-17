package log

import (
	"context"
	"log/slog"

	"github.com/rs/zerolog"
)

// Slog is the anacrolix/torrent client's slog handler, logging to zerolog as Torrent does. It
// writes to zerolog itself: anacrolix/log's own slog handler panics on the client's critical
// level (slog.LevelError+1), which the client sends it once Slogger is set.
type Slog struct {
	L zerolog.Logger
	// attrs are the handler's WithAttrs attributes, keys prefixed with their group
	attrs []slog.Attr
	group string
}

var _ slog.Handler = &Slog{}

// event starts an event at the zerolog level Torrent uses for the slog level.
func (h *Slog) event(level slog.Level) *zerolog.Event {
	switch {
	case level < slog.LevelInfo:
		return h.L.Debug()
	case level < slog.LevelWarn:
		return h.L.Debug().Str("error-type", "info")
	case level < slog.LevelError:
		return h.L.Warn()
	case level == slog.LevelError:
		return h.L.Warn().Str("error-type", "error")
	default:
		return h.L.Warn().Str("error-type", "critical")
	}
}

func (h *Slog) Enabled(_ context.Context, level slog.Level) bool {
	want := zerolog.WarnLevel
	if level < slog.LevelWarn {
		want = zerolog.DebugLevel
	}
	return h.L.GetLevel() <= want && zerolog.GlobalLevel() <= want
}

func (h *Slog) Handle(_ context.Context, r slog.Record) error {
	e := h.event(r.Level)
	if !e.Enabled() {
		return nil
	}
	if len(h.attrs) > 0 || r.NumAttrs() > 0 {
		attrs := zerolog.Dict()
		for _, a := range h.attrs {
			attrs = attrs.Str(a.Key, a.Value.Resolve().String())
		}
		r.Attrs(func(a slog.Attr) bool {
			attrs = attrs.Str(h.key(a.Key), a.Value.Resolve().String())
			return true
		})
		e = e.Dict("attrs", attrs)
	}
	e.Msg(r.Message)
	return nil
}

func (h *Slog) key(k string) string {
	if h.group == "" {
		return k
	}
	return h.group + "." + k
}

func (h *Slog) WithAttrs(attrs []slog.Attr) slog.Handler {
	c := *h
	c.attrs = append(append([]slog.Attr{}, h.attrs...), make([]slog.Attr, 0, len(attrs))...)
	for _, a := range attrs {
		c.attrs = append(c.attrs, slog.Attr{Key: h.key(a.Key), Value: a.Value})
	}
	return &c
}

func (h *Slog) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	c.group = h.key(name)
	return &c
}
