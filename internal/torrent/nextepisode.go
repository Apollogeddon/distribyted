package torrent

import (
	"cmp"
	"path"
	"slices"
	"strings"

	"github.com/Apollogeddon/distribyted/internal/fs"
	dlog "github.com/Apollogeddon/distribyted/internal/log"
)

// When an episode is nearly over, the next one's first minutes and its end are downloaded,
// so it starts at once and plays while the rest arrives. The next episode is the next file of
// the same kind in the folder the playing one is linked into, as Sonarr names a season's
// episodes in order; failing that, the next in the torrent's own folder, as in a season pack.
// The same goes for the next track, chapter or page, which is small enough to download whole.

// wholeNextFile is the largest next file that's downloaded whole.
const wholeNextFile = 64 << 20

// PrepareNextEpisodes has s get the next episode ready whenever one of cfs's torrent files is
// nearly read through.
func PrepareNextEpisodes(s *Service, cfs *fs.ContainerFs) {
	l := dlog.Logger("next-episode")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextEpisode = func(route, p string, lead int64) {
		src := path.Join("/", route, p)
		next, ok := nextEpisodeOf(s, cfs, src)
		if !ok {
			return
		}
		f, err := cfs.Open(next)
		if err != nil {
			return
		}
		defer func() { _ = f.Close() }()
		req := fs.Request{What: fs.PrepareLead, Lead: lead, Why: fs.ReasonNextEpisode}
		if f.Size() <= wholeNextFile {
			req = fs.Request{What: fs.PrepareAll, Why: fs.ReasonNextEpisode}
		}
		if pf, ok := f.(fs.Preparer); ok && pf.Prepare(req) {
			l.Debug().Str("playing", src).Str(dlog.KeyPath, next).Int64("lead_bytes", req.Lead).
				Msg("getting the next file ready")
		}
	}
}

func (s *Service) nearEnd(route, _, p string, lead int64) {
	s.mu.Lock()
	next := s.nextEpisode
	s.mu.Unlock()
	if next == nil {
		return
	}
	next(route, p, lead)
}

// nextEpisodeOf finds the file to play after src, a torrent's file in cfs.
func nextEpisodeOf(s *Service, cfs *fs.ContainerFs, src string) (string, bool) {
	if links, err := s.db.ListLinks(); err == nil {
		var at []string
		for newpath, v := range links {
			if IsLinkSource(v) && cleanRoute(v) == src {
				at = append(at, cleanRoute(newpath))
			}
		}
		slices.Sort(at)
		for _, p := range at {
			if next, ok := nextInFolder(cfs, p); ok {
				return next, true
			}
		}
	}
	return nextInFolder(cfs, src)
}

// nextInFolder is the file after p in its folder, in name order, with the same extension.
func nextInFolder(cfs *fs.ContainerFs, p string) (string, bool) {
	dir, name := path.Dir(p), path.Base(p)
	children, err := cfs.ReadDir(dir)
	if err != nil {
		return "", false
	}
	ext := strings.ToLower(path.Ext(name))
	var names []string
	for n, f := range children {
		if !f.IsDir() && strings.ToLower(path.Ext(n)) == ext {
			names = append(names, n)
		}
	}
	slices.SortFunc(names, naturalOrder)
	i := slices.Index(names, name)
	if i < 0 || i+1 >= len(names) {
		return "", false
	}
	return path.Join(dir, names[i+1]), true
}

// naturalOrder compares names as people number them: Track 2 comes before Track 10.
func naturalOrder(a, b string) int {
	x, y := a, b
	for x != "" && y != "" {
		nx, restX := leadingNumber(x)
		ny, restY := leadingNumber(y)
		if nx == "" || ny == "" {
			if x[0] != y[0] {
				return cmp.Compare(x[0], y[0])
			}
			x, y = x[1:], y[1:]
			continue
		}
		// without leading zeros, the longer number is the larger
		if c := cmp.Or(cmp.Compare(len(nx), len(ny)), cmp.Compare(nx, ny)); c != 0 {
			return c
		}
		x, y = restX, restY
	}
	// one starts the other, or they differ in leading zeros alone
	return cmp.Or(cmp.Compare(len(x), len(y)), cmp.Compare(a, b))
}

// leadingNumber splits the digits s starts with from the rest, without their leading zeros.
func leadingNumber(s string) (number, rest string) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return "", s
	}
	number = strings.TrimLeft(s[:i], "0")
	if number == "" {
		number = "0"
	}
	return number, s[i:]
}
