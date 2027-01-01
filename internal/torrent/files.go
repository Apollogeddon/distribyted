package torrent

import (
	"errors"
	"slices"

	"github.com/Apollogeddon/distribyted/internal/fs"
)

// A torrent's folder can leave out files, so an app that reads every file it finds in a season
// pack reads only the episodes that were chosen. What isn't listed still opens by its path.

var (
	// ErrNoMetadata is returned for a torrent whose files aren't known yet.
	ErrNoMetadata = errors.New("the torrent's metadata hasn't arrived yet")
	// ErrNoSuchFile is returned for a file number that a torrent doesn't have.
	ErrNoSuchFile = errors.New("the torrent has no such file")
)

// TorrentFile is one of a torrent's files.
type TorrentFile struct {
	Path   string
	Size   int64
	Listed bool
}

// Files returns a torrent's files in its own order, or none before its metadata arrives.
func (s *Service) Files(hash string) ([]TorrentFile, error) {
	t, ok := s.Torrent(hash)
	if !ok {
		return nil, ErrTorrentNotFound
	}
	if t.Info() == nil {
		return nil, nil
	}
	unlisted, err := s.db.LoadUnlisted(hash)
	if err != nil {
		return nil, err
	}
	files := t.Files()
	out := make([]TorrentFile, 0, len(files))
	for _, f := range files {
		out = append(out, TorrentFile{Path: f.Path(), Size: f.Length(), Listed: !slices.Contains(unlisted, f.Path())})
	}
	return out, nil
}

// ListFiles has the torrent's folder list the files with those numbers, or leave them out, in
// every route it's in. The other files stay as they are.
func (s *Service) ListFiles(hash string, numbers []int, listed bool) error {
	changed, err := s.listFiles(hash, numbers, listed)
	if err != nil {
		return err
	}
	s.s.settled(hash)
	// an app that sends the same choice again mustn't stop what's being saved
	if changed && s.keeper != nil {
		s.keeper.filesChosen(hash)
	}
	return nil
}

func (s *Service) listFiles(hash string, numbers []int, listed bool) (changed bool, err error) {
	s.choosing.Lock()
	defer s.choosing.Unlock()
	files, err := s.Files(hash)
	if err != nil {
		return false, err
	}
	if len(files) == 0 {
		return false, ErrNoMetadata
	}
	for _, n := range numbers {
		if n < 0 || n >= len(files) {
			return false, ErrNoSuchFile
		}
		changed = changed || files[n].Listed != listed
		files[n].Listed = listed
	}
	var unlisted []string
	for _, f := range files {
		if !f.Listed {
			unlisted = append(unlisted, f.Path)
		}
	}
	if len(unlisted) == 0 {
		err = s.db.ForgetUnlisted(hash)
	} else {
		err = s.db.SaveUnlisted(hash, unlisted)
	}
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// removed meanwhile, which forgot what was saved for it before this saved it again
	if len(s.s.GetRoutesFromHash(hash)) == 0 {
		return false, errors.Join(ErrTorrentNotFound, s.db.ForgetUnlisted(hash))
	}
	for _, f := range s.fss {
		if tfs, ok := f.(*fs.TorrentFS); ok {
			tfs.Unlist(hash, unlisted)
		}
	}
	return changed, nil
}
