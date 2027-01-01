package torrent

import (
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/anacrolix/torrent/metainfo"

	"github.com/Apollogeddon/distribyted/internal/config"
	"github.com/Apollogeddon/distribyted/internal/fs"
	dlog "github.com/Apollogeddon/distribyted/internal/log"
)

// A paused torrent isn't saved to disk and sends nothing to others. It still downloads what someone plays of it, as
// that's nobody's background work, and a read that waited for the pause to end would hang the player.

// pauses are the torrents that are paused, over restarts.
type pauses struct {
	mu     sync.Mutex
	path   string // or "" to keep them nowhere
	all    bool   // every torrent, those added later too
	hashes map[string]bool
}

type pauseRecord struct {
	All    bool     `json:"all,omitempty"`
	Hashes []string `json:"hashes,omitempty"`
}

func (p *pauses) has(hash string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.all || p.hashes[hash]
}

// change changes them, and saves them if that made a difference. It changes nothing when they can't be saved.
func (p *pauses) change(f func(all bool, hashes map[string]bool) (bool, map[string]bool)) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	was := maps.Clone(p.hashes)
	if was == nil {
		was = map[string]bool{}
	}
	all, hashes := f(p.all, was)
	if all == p.all && maps.Equal(hashes, p.hashes) {
		return nil
	}
	if p.path != "" {
		b, err := json.Marshal(pauseRecord{All: all, Hashes: slices.Sorted(maps.Keys(hashes))})
		if err == nil {
			err = config.WriteWhole(p.path, b)
		}
		if err != nil {
			return err
		}
	}
	p.all, p.hashes = all, hashes
	return nil
}

// KeepPauses has which torrents are paused kept in the file at path, and takes those there from it. It must be called
// before KeepCopies and Load.
func (s *Service) KeepPauses(path string) error {
	var r pauseRecord
	err := readRecord(path, &r)
	p := &s.s.pauses
	p.mu.Lock()
	defer p.mu.Unlock()
	p.path, p.all, p.hashes = path, r.All, map[string]bool{}
	for _, h := range r.Hashes {
		p.hashes[h] = true
	}
	return err
}

// sharedFolders stands for the torrents of the "servers" folders among the paused: they're in no route, and their hash
// changes with what's in the folder.
const sharedFolders = "shared folders"

// PauseWith has the folders shared as torrents pause with everything else.
func (s *Service) PauseWith(servers []*Server) {
	s.servers = servers
	for _, v := range servers {
		v.pause(s.s.pauses.has(sharedFolders))
	}
}

// here are the torrents in the routes, and those still being added to one.
func (s *Service) here() map[string]bool {
	out := map[string]bool{}
	s.adds.Lock()
	for h := range s.adding {
		// one from a file that can't be read has its path there
		if len(h) == hex.EncodedLen(metainfo.HashSize) {
			out[h] = true
		}
	}
	s.adds.Unlock()
	for h := range s.s.GetAllTorrents() {
		out[h] = true
	}
	return out
}

// everyTorrent is what hashes is for all of them, as in the qBittorrent API.
const everyTorrent = "all"

// Pause pauses torrents, by hash. "all" on its own is every torrent, and those added until they're resumed.
func (s *Service) Pause(hashes []string) error {
	s.pausing.Lock()
	defer s.pausing.Unlock()
	here := s.here()
	return s.pausesChanged(s.s.pauses.change(func(all bool, paused map[string]bool) (bool, map[string]bool) {
		if all || isAll(hashes) {
			return true, map[string]bool{}
		}
		for _, h := range hashes {
			if h = strings.ToLower(h); here[h] {
				paused[h] = true
			}
		}
		return false, paused
	}))
}

// Resume goes on with them.
func (s *Service) Resume(hashes []string) error {
	s.pausing.Lock()
	defer s.pausing.Unlock()
	here := s.here()
	return s.pausesChanged(s.s.pauses.change(func(all bool, paused map[string]bool) (bool, map[string]bool) {
		if isAll(hashes) {
			return false, map[string]bool{}
		}
		hashes := slices.DeleteFunc(slices.Clone(hashes), func(h string) bool { return !here[strings.ToLower(h)] })
		if len(hashes) == 0 {
			return all, paused
		}
		if all {
			for h := range here {
				paused[h] = true
			}
			paused[sharedFolders] = true
		}
		for _, h := range hashes {
			delete(paused, strings.ToLower(h))
		}
		return false, paused
	}))
}

func isAll(hashes []string) bool {
	return len(hashes) == 1 && strings.EqualFold(hashes[0], everyTorrent)
}

func (s *Service) pausesChanged(err error) error {
	if err != nil {
		return err
	}
	for hash, t := range s.s.GetAllTorrents() {
		s.pauseUpload(hash, t)
	}
	for _, v := range s.servers {
		v.pause(s.s.pauses.has(sharedFolders))
	}
	if s.keeper != nil {
		s.keeper.pausesChanged()
	}
	return nil
}

// pauseUpload has a torrent send to others only while it isn't paused.
func (s *Service) pauseUpload(hash string, t fs.Torrent) {
	u, ok := t.(interface {
		AllowDataUpload()
		DisallowDataUpload()
	})
	if !ok || isClosed(t) {
		return
	}
	if s.s.pauses.has(hash) {
		u.DisallowDataUpload()
	} else {
		u.AllowDataUpload()
	}
}

// pausesChanged stops saving those that are paused. What they have on the disk stays, for when they go on.
func (k *keeper) pausesChanged() {
	k.mu.Lock()
	for j, r := range k.running {
		if k.s.s.pauses.has(j.hash) {
			r.stop()
		}
	}
	k.mu.Unlock()
	k.nudge()
}

// forgetPause is for a torrent that's gone: added again, it isn't paused.
func (s *Service) forgetPause(hash string) {
	if err := s.s.pauses.change(func(all bool, paused map[string]bool) (bool, map[string]bool) {
		delete(paused, hash)
		return all, paused
	}); err != nil {
		s.log.Warn().Err(err).Str(dlog.KeyHash, hash).Msg("forgetting that a torrent was paused")
	}
}

// Paused reports whether a torrent is paused, and AllPaused whether every one is.
func (s *Stats) Paused(hash string) bool { return s.pauses.has(hash) }

func (s *Stats) AllPaused() bool {
	s.pauses.mu.Lock()
	defer s.pauses.mu.Unlock()
	return s.pauses.all
}
