package fs

import (
	"errors"
	"io"
	"maps"
	"os"
	"path"
	"strings"
	"sync"

	dlog "github.com/Apollogeddon/distribyted/internal/log"
	"github.com/rs/zerolog"
)

const separator = "/"

type FsFactory func(f File) (Filesystem, error)

func GetSupportedFactories() map[string]FsFactory {
	return map[string]FsFactory{
		".zip": archiveFactory(&Zip{}),
		".rar": archiveFactory(&Rar{}),
		".7z":  archiveFactory(&SevenZip{}),
	}
}

// archiveFactory opens an archive file as a folder, reading it through a handle of its own, with
// the other files it's split over.
func archiveFactory(l loader) FsFactory {
	return func(f File) (Filesystem, error) {
		if tf := torrentFileOf(f); tf != nil {
			if _, isRar := l.(*Rar); isRar {
				return NewArchive(tf.NewHandle(), tf.len, &Rar{name: path.Base(tf.path), beside: tf.siblings}), nil
			}
			if strings.HasSuffix(tf.path, ".001") {
				r := &joinedReader{}
				return NewArchive(r, 0, &cutArchive{loader: l, first: tf, r: r}), nil
			}
			f = tf.NewHandle()
		}
		if af, ok := f.(*ArchiveFile); ok {
			f = af.NewHandle()
		}
		return NewArchive(f, f.Size(), l), nil
	}
}

type storage struct {
	mu        sync.RWMutex
	factories map[string]FsFactory
	log       zerolog.Logger

	files       map[string]File
	filesystems map[string]Filesystem
	// sources holds the file each archive in filesystems was opened from, so the archive
	// goes with its torrent and a link to it links the file
	sources  map[string]File
	children map[string]map[string]File
}

func newStorage(factories map[string]FsFactory) *storage {
	s := &storage{
		files:       make(map[string]File),
		children:    make(map[string]map[string]File),
		filesystems: make(map[string]Filesystem),
		sources:     make(map[string]File),
		factories:   factories,
		log:         dlog.Logger("fs-storage"),
	}

	_ = s.Add(&Dir{}, separator) // root "/" always succeeds
	return s
}

func (s *storage) Has(path string) bool {
	f, _ := s.Get(path)
	return f != nil
}

// IsOwned reports whether p is an entry this storage holds itself (a link, a
// Mkdir/Create'd directory or file, or a linked archive) — the only kind
// Remove/Rename can safely act on. It deliberately excludes route mount
// points: while removeLocked *will* delete one without error (nothing guards
// against it), doing so silently unmounts it rather than going through proper
// route teardown, so callers must never treat that as a safe, "ownable"
// delete target.
func (s *storage) IsOwned(p string) bool {
	_, ok := s.Owned(p)
	return ok
}

// Owned returns the entry at p if it's one of this storage's own: a file or folder held
// in s.files, or an archive that was linked here, which is mounted as a folder but held as
// the archive file in s.sources. A route's mount has no source, so it's never owned.
func (s *storage) Owned(p string) (File, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	p = clean(p)
	if f, ok := s.files[p]; ok {
		return f, true
	}
	f, ok := s.sources[p]
	return f, ok
}

// mounted holds what the filesystems mounted over a path and its parents have there, looked
// up before a change takes the lock: opening a path inside an archive reads the archive, which
// can take until the read timeout, and holding the lock meanwhile would stall every other path.
type mounted map[string]File

// lookUpMounted finds what the mounted filesystems have at p and each of its parents.
func (s *storage) lookUpMounted(p string) mounted {
	type lookup struct {
		fs  Filesystem
		sub string
	}
	lookups := make(map[string]lookup)
	s.mu.RLock()
	for q := clean(p); ; {
		if _, own := s.files[q]; !own {
			if fsp, fs, ok := s.matchFilesystemLocked(q); ok {
				lookups[q] = lookup{fs, separator + strings.TrimPrefix(q, fsp)}
			}
		}
		if q == separator {
			break
		}
		base, _ := path.Split(q)
		q = clean(base)
	}
	s.mu.RUnlock()

	m := make(mounted, len(lookups))
	for q, l := range lookups {
		if f, _ := l.fs.Open(l.sub); f != nil {
			m[q] = f
		}
	}
	return m
}

// hasLocked reports whether p is held here, or in a mounted filesystem as m found it.
func (s *storage) hasLocked(p string, m mounted) bool {
	f, _ := s.getLocked(p, m)
	return f != nil
}

func (s *storage) getLocked(p string, m mounted) (File, error) {
	p = clean(p)
	if f := s.files[p]; f != nil {
		return f, nil
	}
	if f := m[p]; f != nil {
		return f, nil
	}
	return nil, os.ErrNotExist
}

func (s *storage) AddFS(fs Filesystem, p string) error {
	p = clean(p)
	m := s.lookUpMounted(p)
	s.mu.Lock()
	defer s.mu.Unlock()

	// something is already there: another mount, or a folder or file of the user's own.
	// Mounting over it would hide what it holds, so the caller has to know the route
	// didn't appear.
	if _, mounted := s.filesystems[p]; mounted || s.hasLocked(p, m) {
		return os.ErrExist
	}

	if err := s.createParentLocked(p, &Dir{}, m); err != nil {
		return err
	}
	s.filesystems[p] = fs
	return nil
}

func (s *storage) Add(f File, p string) error {
	m := s.lookUpMounted(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addLocked(f, p, m)
}

func (s *storage) addLocked(f File, p string, m mounted) error {
	p = clean(p)
	if dir, err := s.getLocked(p, m); err == nil {
		if !dir.IsDir() {
			return os.ErrExist
		}
		return nil
	}

	if p == separator {
		s.files[p] = f
		f.SetIno(GenerateIno())
		f.IncNlink()
		return nil
	}

	var archive Filesystem
	if ffs := s.factories[archiveExt(f, p)]; ffs != nil {
		var err error
		if archive, err = ffs(f); err != nil {
			return err
		}
	}

	// the parent comes first: under a file there's none to make, and an entry kept without one
	// would be listed nowhere, yet still count as a link to its torrent
	if err := s.createParentLocked(p, f, m); err != nil {
		return err
	}
	if archive != nil {
		s.filesystems[p] = archive
		s.sources[p] = f
	} else {
		s.files[p] = f
	}
	f.SetIno(GenerateIno())
	f.IncNlink()
	return nil
}

// ErrNotEmpty is returned for removing or renaming a folder that still has entries.
var ErrNotEmpty = errors.New("directory not empty")

func (s *storage) Remove(p string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.children[clean(p)]) > 0 {
		return ErrNotEmpty
	}
	return s.removeLocked(p, nil)
}

// HasChildren reports whether the folder at p has any entries.
func (s *storage) HasChildren(p string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.children[clean(p)]) > 0
}

// RemovePaths removes p and reports every path actually deleted, including
// any empty parent directories pruned as a side effect.
func (s *storage) RemovePaths(p string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.children[clean(p)]) > 0 {
		return nil, ErrNotEmpty
	}
	var removed []string
	err := s.removeLocked(p, &removed)
	return removed, err
}

// removeLocked removes p, appending every path deleted — p itself plus any
// pruned empty parents — to removed if non-nil.
func (s *storage) removeLocked(p string, removed *[]string) error {
	p = clean(p)
	f, ok := s.files[p]
	if !ok {
		// Check filesystems
		if _, ok := s.filesystems[p]; !ok {
			return os.ErrNotExist
		}
		if src, ok := s.sources[p]; ok {
			src.DecNlink()
		}
	} else {
		f.DecNlink()
	}

	if fsys, ok := s.filesystems[p]; ok {
		if c, ok := fsys.(io.Closer); ok {
			_ = c.Close()
		}
	}
	delete(s.files, p)
	delete(s.filesystems, p)
	delete(s.sources, p)
	delete(s.children, p)
	if removed != nil {
		*removed = append(*removed, p)
	}

	base, filename := path.Split(p)
	base = clean(base)

	if children, ok := s.children[base]; ok {
		delete(children, filename)
		// Prune empty parent directory recursively
		if len(s.children[base]) == 0 && base != separator {
			// Don't prune if it's a mountpoint
			if _, isMount := s.filesystems[base]; !isMount {
				_ = s.removeLocked(base, removed) // best-effort empty-dir pruning
			}
		}
	}

	return nil
}

// HasHash reports whether any entry directly held by this storage (not
// delegated to a mounted sub-filesystem) still matches hash h.
func (s *storage) HasHash(h string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, f := range s.files {
		if f.MatchHash(h) {
			return true
		}
	}
	for _, f := range s.sources {
		if f.MatchHash(h) {
			return true
		}
	}
	return false
}

// sourcer is a filesystem that can say which file an archive it opened as a folder was
// opened from.
type sourcer interface {
	Source(p string) (File, bool)
}

// Source returns the file the archive mounted at p was opened from, here or in the
// filesystem mounted over p: an archive inside a torrent is opened by the torrent's route.
func (s *storage) Source(p string) (File, bool) {
	p = clean(p)
	s.mu.RLock()
	f, ok := s.sources[p]
	fsp, mfs, mounted := s.matchFilesystemLocked(p)
	s.mu.RUnlock()
	if ok {
		return f, true
	}
	if !mounted || fsp == p {
		return nil, false
	}
	if src, ok := mfs.(sourcer); ok {
		return src.Source(separator + strings.TrimPrefix(p, fsp))
	}
	return nil, false
}

// RemoveByHash removes entries matching hash h held directly by this
// storage (not delegated to a mounted sub-filesystem), reporting every path
// deleted including pruned parents.
func (s *storage) RemoveByHash(h string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	var removed []string
	for p, f := range s.files {
		if f.MatchHash(h) {
			if err := s.removeLocked(p, &removed); err != nil {
				s.log.Error().Err(err).Str(dlog.KeyPath, p).Msg("failed to remove file from storage during hash eviction")
			}
		}
	}
	// archives inside the torrent are mounted as folders, not held as files
	for p, f := range s.sources {
		if f.MatchHash(h) {
			if err := s.removeLocked(p, &removed); err != nil {
				s.log.Error().Err(err).Str(dlog.KeyPath, p).Msg("failed to remove archive from storage during hash eviction")
			}
		}
	}
	return removed
}

func (s *storage) createParentLocked(p string, f File, m mounted) error {
	base, filename := path.Split(p)
	base = clean(base)

	if err := s.addLocked(&Dir{}, base, m); err != nil {
		return err
	}

	if _, ok := s.children[base]; !ok {
		s.children[base] = make(map[string]File)
	}

	if filename != "" {
		s.children[base][filename] = f
	}

	return nil
}

// Children lists what's in the folder at path. The mounted filesystem's listing is read with
// the lock released: an archive's first listing reads the archive, which can take until the
// read timeout, and holding the lock meanwhile would stall every other path.
func (s *storage) Children(path string) (map[string]File, error) {
	path = clean(path)

	s.mu.RLock()
	own := maps.Clone(s.children[path])
	_, isOwn := s.files[path]
	fsp, fs, isMounted := s.matchFilesystemLocked(path)
	s.mu.RUnlock()

	l := make(map[string]File)

	// Get children from sub-filesystems
	if isMounted && path != separator {
		files, err := fs.ReadDir(strings.TrimPrefix(path, fsp))
		if err == nil {
			maps.Copy(l, files)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}

	// Merge with children from the container itself
	maps.Copy(l, own)

	if len(l) == 0 && !isOwn {
		if !isMounted {
			return nil, os.ErrNotExist
		}
		if f, _ := fs.Open(separator + strings.TrimPrefix(path, fsp)); f == nil {
			return nil, os.ErrNotExist
		}
	}

	return l, nil
}

// Get returns the file at path, opening it in the filesystem mounted over it with the lock
// released, as Children does.
func (s *storage) Get(path string) (File, error) {
	path = clean(path)

	s.mu.RLock()
	f := s.files[path]
	fsp, fs, isMounted := s.matchFilesystemLocked(path)
	s.mu.RUnlock()

	if f != nil {
		return f, nil
	}
	if !isMounted {
		return nil, os.ErrNotExist
	}
	if f, _ := fs.Open(separator + strings.TrimPrefix(path, fsp)); f != nil {
		return f, nil
	}
	return nil, os.ErrNotExist
}

// matchFilesystemLocked finds the mounted filesystem whose mount path is the
// longest match for p — either exactly p, or a proper path-segment prefix
// of it (fsp followed by "/"). Two things a plain strings.HasPrefix(p, fsp)
// gets wrong: (1) it treats mount "/movies" as matching path
// "/movies-4k/file.mkv" too, since there's no separator boundary; (2)
// picking whichever mount an unordered map iteration happens to reach
// first — rather than the longest/most specific match — misroutes a nested
// mount (e.g. an archive file mounted inside a route) to its parent route
// instead, non-deterministically depending on iteration order.
func (s *storage) matchFilesystemLocked(p string) (string, Filesystem, bool) {
	bestFsp := ""
	var bestFs Filesystem
	found := false
	for fsp, fs := range s.filesystems {
		if p != fsp && !strings.HasPrefix(p, fsp+separator) {
			continue
		}
		if !found || len(fsp) > len(bestFsp) {
			bestFsp, bestFs, found = fsp, fs, true
		}
	}
	return bestFsp, bestFs, found
}

func clean(p string) string {
	return path.Clean(separator + strings.ReplaceAll(p, "\\", "/"))
}
