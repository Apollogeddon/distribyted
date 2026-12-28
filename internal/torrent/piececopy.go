package torrent

import (
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/anacrolix/missinggo/v2/filecache"
	"github.com/anacrolix/missinggo/v2/resource"
	"github.com/anacrolix/torrent/metainfo"
)

// A copy being written to disk (keep.go) downloads the whole torrent. Through the piece cache, that
// would push out everything else in it, what's being watched included. So its pieces are set
// aside as they complete, in the folder of pieces still downloading, which evicts nothing, for
// the moment it takes to write them to the copy; from then on they're read back from there.

// takeAside has pieces set aside go to partial, which it clears of any an earlier run left.
func (c *PieceCache) takeAside(partial *filecache.Cache) {
	c.partial = partial
	var left []string
	partial.WalkItems(func(it filecache.ItemInfo) {
		if p := filepath.ToSlash(string(it.Path)); strings.HasPrefix(p, completedDir+"/") {
			left = append(left, p)
		}
	})
	for _, p := range left {
		_ = forget(partial, p)
	}
}

// setAside has a piece complete outside the caches, until bringBack. It reports whether it can.
func (c *PieceCache) setAside(hexHash string) bool {
	if c == nil || c.partial == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.aside[hexHash] = struct{}{}
	return true
}

// bringBack ends setAside, and forgets the piece if it had completed.
func (c *PieceCache) bringBack(hexHash string) {
	if c == nil || c.partial == nil {
		return
	}
	c.mu.Lock()
	delete(c.aside, hexHash)
	c.mu.Unlock()
	_ = forget(c.partial, path.Join(completedDir, hexHash))
}

// keptKey is the start of a piece's hash.
type keptKey [8]byte

func keyOf(h metainfo.Hash) keptKey { return keptKey(h[:len(keptKey{})]) }

func (c *PieceCache) keepPiece(k copyPiece) {
	if c == nil {
		return
	}
	h := keyOf(k.hash())
	c.mu.Lock()
	defer c.mu.Unlock()
	if slices.Contains(c.keptMore[h], k) {
		return
	}
	if first, ok := c.kept[h]; !ok {
		c.kept[h] = k
	} else if first != k {
		c.keptMore[h] = append(c.keptMore[h], k)
	}
}

// keptLocked are the copies' pieces with a hash.
func (c *PieceCache) keptLocked(hexHash string) []copyPiece {
	var h metainfo.Hash
	if len(c.kept)+len(c.keptMore) == 0 || h.FromHexString(hexHash) != nil {
		return nil
	}
	var out []copyPiece
	if k, ok := c.kept[keyOf(h)]; ok && k.hash() == h {
		out = append(out, k)
	}
	for _, k := range c.keptMore[keyOf(h)] {
		if k.hash() == h {
			out = append(out, k)
		}
	}
	return out
}

// dropKept forgets the kept pieces of the copies that gone picks.
func (c *PieceCache) dropKept(gone func(*diskCopy) bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.DeleteFunc(c.kept, func(_ keptKey, k copyPiece) bool { return gone(k.d) })
	for h, ks := range c.keptMore {
		rest := slices.DeleteFunc(ks, func(k copyPiece) bool { return gone(k.d) })
		if len(rest) == 0 {
			delete(c.keptMore, h)
		} else {
			c.keptMore[h] = rest
		}
	}
}

// readQuietly reads a cached piece without counting as a use of it, which would have the cache
// evict something else in its place. It reports whether it could.
func (c *PieceCache) readQuietly(hexHash string, b []byte) bool {
	if c == nil {
		return false
	}
	for _, root := range []string{c.mainRoot, c.protectedRoot} {
		if root == "" {
			continue
		}
		f, err := os.Open(filepath.Join(root, completedDir, hexHash))
		if err != nil {
			continue
		}
		_, err = io.ReadFull(f, b)
		_ = f.Close()
		if err == nil {
			return true
		}
	}
	return false
}

// readPiece reads a whole piece from wherever it is, without counting as a use of the cache.
func (c *PieceCache) readPiece(hexHash string, b []byte) bool {
	if c.readQuietly(hexHash, b) {
		return true
	}
	if c == nil {
		return false
	}
	c.mu.RLock()
	_, aside := c.aside[hexHash]
	kept := c.keptLocked(hexHash)
	c.mu.RUnlock()
	if aside {
		if f, err := c.partial.OpenFile(path.Join(completedDir, hexHash), os.O_RDONLY); err == nil {
			_, err = f.ReadAt(b, 0)
			_ = f.Close()
			if err == nil {
				return true
			}
		}
	}
	for _, k := range kept {
		if !k.Intact() {
			continue
		}
		if n, _ := k.ReadAt(b, 0); n == len(b) {
			return true
		}
	}
	return false
}

// completePiece is a complete piece, wherever it is at the time: set aside, in the cache it
// belongs in, or in a kept copy.
type completePiece struct {
	p         routedProvider
	hash, loc string
}

var _ resource.Instance = completePiece{}

func (i completePiece) lookup() (aside bool, kept []copyPiece) {
	i.p.c.mu.RLock()
	defer i.p.c.mu.RUnlock()
	_, aside = i.p.c.aside[i.hash]
	return aside, i.p.c.keptLocked(i.hash)
}

func (i completePiece) cached() (resource.Instance, error) {
	// keyed by its OS path, as a cache does those it finds at start
	if i.p.protected != nil && i.p.c.isStart(i.hash) {
		return i.p.protected.NewInstance(filepath.FromSlash(i.loc))
	}
	return i.p.main.NewInstance(filepath.FromSlash(i.loc))
}

// places are where the piece may be, but for kept copies, the one to write it to first.
func (i completePiece) places(aside bool) ([]resource.Instance, error) {
	cached, err := i.cached()
	if err != nil || !aside {
		return []resource.Instance{cached}, err
	}
	a, err := i.p.partial.NewInstance(i.loc)
	return []resource.Instance{a, cached}, err
}

func (i completePiece) Stat() (os.FileInfo, error) {
	aside, kept := i.lookup()
	places, err := i.places(aside)
	if err != nil {
		return nil, err
	}
	for _, p := range places {
		var fi os.FileInfo
		if fi, err = p.Stat(); err == nil {
			return fi, nil
		}
	}
	for _, k := range kept {
		if k.Intact() {
			return keptInfo{name: i.hash, size: k.Size()}, nil
		}
	}
	return nil, err
}

func (i completePiece) ReadAt(b []byte, off int64) (int, error) {
	n, err := i.readAt(b, off)
	if n == 0 && errors.Is(err, fs.ErrNotExist) {
		// it may have just gone from being set aside to its kept copy
		n, err = i.readAt(b, off)
	}
	return n, err
}

func (i completePiece) readAt(b []byte, off int64) (int, error) {
	aside, kept := i.lookup()
	places, err := i.places(aside)
	if err != nil {
		return 0, err
	}
	for _, p := range places {
		var n int
		if n, err = p.ReadAt(b, off); n > 0 || !errors.Is(err, fs.ErrNotExist) {
			return n, err
		}
	}
	for _, k := range kept {
		if !k.Intact() {
			continue
		}
		if n, kerr := k.ReadAt(b, off); kerr == nil || errors.Is(kerr, io.EOF) {
			return n, kerr
		}
	}
	return 0, err
}

func (i completePiece) Get() (io.ReadCloser, error) {
	fi, err := i.Stat()
	if err != nil {
		return nil, err
	}
	return io.NopCloser(io.NewSectionReader(i, 0, fi.Size())), nil
}

func (i completePiece) Put(r io.Reader) error {
	aside, _ := i.lookup()
	places, err := i.places(aside)
	if err != nil {
		return err
	}
	return places[0].Put(r)
}

func (i completePiece) WriteAt(b []byte, off int64) (int, error) {
	aside, _ := i.lookup()
	places, err := i.places(aside)
	if err != nil {
		return 0, err
	}
	return places[0].WriteAt(b, off)
}

// Delete follows a read that found the piece unusable, so a kept copy's isn't used again either.
func (i completePiece) Delete() error {
	aside, kept := i.lookup()
	places, err := i.places(aside)
	if err != nil {
		return err
	}
	for _, k := range kept {
		k.Distrust()
	}
	var errs []error
	for _, p := range places {
		errs = append(errs, p.Delete())
	}
	return errors.Join(errs...)
}

type keptInfo struct {
	name string
	size int64
}

func (i keptInfo) Name() string     { return i.name }
func (i keptInfo) Size() int64      { return i.size }
func (keptInfo) Mode() os.FileMode  { return 0o400 }
func (keptInfo) ModTime() time.Time { return time.Time{} }
func (keptInfo) IsDir() bool        { return false }
func (keptInfo) Sys() any           { return nil }
