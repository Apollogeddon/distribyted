package log

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const (
	repeatEvery = time.Minute
	// maxRepeats bounds the messages held at once; past it a message is logged as it comes
	maxRepeats = 1024
)

// readFailures are what the torrent client's reader logs for every read that fails, retries
// included, so a stream with too few peers writes them without end.
var readFailures = map[string]bool{
	"initial read failed":                 true,
	"read failed after reader reset":      true,
	"read failed after completion resync": true,
}

type repeatKey struct{ torrent, msg, err string }

// repeat is a message logged in the last repeatEvery, with what came since.
type repeat struct {
	last  slog.Record
	h     *Slog
	count int
}

// repeats limits each torrent's read failures to one of a kind every repeatEvery. The first is
// logged at once; the latest of those that follow is logged when the time is up, with how many
// were left out, and a message that has gone quiet is forgotten then.
type repeats struct {
	mu   sync.Mutex
	seen map[repeatKey]*repeat
}

// hold reports whether r is a repeat, which it keeps to log later.
func (l *repeats) hold(h *Slog, r slog.Record) bool {
	if !readFailures[r.Message] {
		return false
	}
	k := repeatKey{torrent: h.torrent(), msg: r.Message, err: errorKind(r)}
	if k.torrent == "" {
		return false
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if s := l.seen[k]; s != nil {
		s.last, s.h = r.Clone(), h
		s.count++
		return true
	}
	if len(l.seen) < maxRepeats {
		l.seen[k] = &repeat{}
		time.AfterFunc(repeatEvery, func() { l.flush(k) })
	}
	return false
}

func (l *repeats) flush(k repeatKey) {
	l.mu.Lock()
	s := *l.seen[k]
	if s.count == 0 {
		delete(l.seen, k)
	} else {
		l.seen[k] = &repeat{}
		time.AfterFunc(repeatEvery, func() { l.flush(k) })
	}
	l.mu.Unlock()

	if s.count > 0 {
		s.h.write(s.last, s.count-1)
	}
}

// torrent is the infohash in the "torrent" group (name, ih) the client's torrents add to their
// logger. The name isn't used, as it changes once the metadata arrives.
func (h *Slog) torrent() string {
	for _, a := range h.attrs {
		if a.Key != "torrent" || a.Value.Kind() != slog.KindGroup {
			continue
		}
		for _, g := range a.Value.Group() {
			if g.Key == "ih" {
				return g.Value.String()
			}
		}
	}
	return ""
}

// errorKind is the text of the record's error without the file's path, which names the piece:
// the same failure moving on through a film is still a repeat.
func errorKind(r slog.Record) string {
	var kind string
	r.Attrs(func(a slog.Attr) bool {
		if a.Key != "err" {
			return true
		}
		err, ok := a.Value.Any().(error)
		if !ok {
			kind = a.Value.String()
			return false
		}
		kind = fmt.Sprint(err)
		if pe, ok := errors.AsType[*fs.PathError](err); ok && pe.Path != "" {
			kind = strings.ReplaceAll(kind, pe.Path, "")
		}
		return false
	})
	return kind
}
