package loader

import (
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Apollogeddon/distribyted/internal/config"

	dlog "github.com/Apollogeddon/distribyted/internal/log"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/dgraph-io/badger/v4"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

var _ LoaderAdder = &DB{}

const (
	routeRootKey    = "/route"
	linkRootKey     = "/link"
	infoRootKey     = "/info"
	peersRootKey    = "/peers"
	unlistedRootKey = "/unlisted"
	addedRootKey    = "/added"
	keepRootKey     = "/keep"
)

type DB struct {
	db        *badger.DB
	close     chan struct{}
	inMemory  bool
	closeOnce sync.Once
	closeErr  error
	log       zerolog.Logger
}

func NewDB(path string) (*DB, error) {
	l := log.Logger.With().Str("component", "torrent-store").Logger()
	var opts badger.Options
	if path == "" {
		opts = badger.DefaultOptions("").WithInMemory(true)
	} else {
		opts = badger.DefaultOptions(path)
	}

	opts = opts.WithLogger(&dlog.Badger{L: l}).
		WithValueLogFileSize(1<<26 - 1).
		WithValueThreshold(1024).
		WithSyncWrites(true).
		WithBlockCacheSize(8 << 20).
		WithNumMemtables(1).
		// it only learns what of the value log can go as it compacts, which records written over and
		// over, such as those of torrents being saved, don't bring about
		WithCompactL0OnClose(true).
		WithMemTableSize(16 << 20)

	db, err := badger.Open(opts)
	if err != nil {
		return nil, err
	}

	d := &DB{
		db:       db,
		close:    make(chan struct{}),
		inMemory: path == "",
		log:      l,
	}
	if !d.inMemory {
		go d.runGC()
	}

	return d, nil
}

func (l *DB) runGC() {
	stop := l.close
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			l.freeSpace()
		case <-stop:
			return
		}
	}
}

// freeSpace gives back the space of records that were written again since.
func (l *DB) freeSpace() {
	for l.db.RunValueLogGC(0.5) == nil {
	}
}

func (l *DB) ListTorrentPaths() (map[string][]string, error) {
	return nil, nil
}

func (l *DB) AddMagnet(r, m string) error {
	if err := config.ValidateRouteName(r); err != nil {
		return err
	}

	err := l.db.Update(func(txn *badger.Txn) error {
		spec, err := metainfo.ParseMagnetUri(m)
		if err != nil {
			return err
		}

		ih := spec.InfoHash.HexString()

		rp := path.Join(routeRootKey, ih, r)
		return txn.Set([]byte(rp), []byte(m))
	})
	if err != nil {
		return err
	}
	return l.db.Sync()
}

func (l *DB) RemoveFromHash(r, h string) (bool, error) {
	if err := config.ValidateRouteName(r); err != nil {
		return false, err
	}

	tx := l.db.NewTransaction(true)
	defer tx.Discard()

	var mh metainfo.Hash
	if err := mh.FromHexString(h); err != nil {
		return false, err
	}

	rp := path.Join(routeRootKey, h, r)
	if _, err := tx.Get([]byte(rp)); errors.Is(err, badger.ErrKeyNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}

	if err := tx.Delete([]byte(rp)); err != nil {
		return false, err
	}

	return true, tx.Commit()
}

func (l *DB) RoutesOf(h string) ([]string, error) {
	var routes []string
	err := l.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()
		prefix := []byte(path.Join(routeRootKey, h) + "/")
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			if r := string(it.Item().Key()[len(prefix):]); config.ValidateRouteName(r) == nil {
				routes = append(routes, r)
			}
		}
		return nil
	})
	return routes, err
}

func (l *DB) ListMagnets() (map[string][]string, error) {
	tx := l.db.NewTransaction(false)
	defer tx.Discard()

	it := tx.NewIterator(badger.DefaultIteratorOptions)
	defer it.Close()

	prefix := []byte(path.Join(routeRootKey, ""))
	out := make(map[string][]string)
	for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
		item := it.Item()
		k := string(item.Key())
		l.log.Debug().Str("key", k).Msg("found magnet key")
		// key is /route/<hash>/<route_name>
		// routeRootKey + "/" + hash(40) + "/"
		// a key written before route names were validated, such as /route/<hash> for the
		// route ".", has no route segment; skip it rather than fail every startup
		if len(k) <= len(routeRootKey)+42 || k[len(routeRootKey)+41] != '/' {
			l.log.Warn().Str("key", k).Msg("skipping a stored torrent with an invalid route")
			continue
		}
		r := k[len(routeRootKey)+42:]
		if config.ValidateRouteName(r) != nil {
			l.log.Warn().Str("key", k).Msg("skipping a stored torrent with an invalid route")
			continue
		}

		val, err := item.ValueCopy(nil)
		if err != nil {
			return nil, err
		}
		out[r] = append(out[r], string(val))
	}

	return out, nil
}

// save writes a record, and has it on disk before it returns.
func (l *DB) save(key string, val []byte) error {
	err := l.db.Update(func(txn *badger.Txn) error { return txn.Set([]byte(key), val) })
	if err != nil {
		return err
	}
	return l.db.Sync()
}

// forget removes a record, and has that on disk before it returns.
func (l *DB) forget(key string) error {
	err := l.db.Update(func(txn *badger.Txn) error { return txn.Delete([]byte(key)) })
	if err != nil {
		return err
	}
	return l.db.Sync()
}

func (l *DB) AddLink(oldpath, newpath string) error {
	return l.save(path.Join(linkRootKey, newpath), []byte(oldpath))
}

// GetLink returns what the link record at newpath holds, if there is one.
func (l *DB) GetLink(newpath string) (string, bool, error) {
	var val []byte
	err := l.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(path.Join(linkRootKey, newpath)))
		if err != nil {
			return err
		}
		val, err = item.ValueCopy(nil)
		return err
	})
	if errors.Is(err, badger.ErrKeyNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(val), true, nil
}

func (l *DB) RemoveLink(targetPath string) error {
	return l.forget(path.Join(linkRootKey, targetPath))
}

func (l *DB) ListLinks() (map[string]string, error) {
	tx := l.db.NewTransaction(false)
	defer tx.Discard()

	it := tx.NewIterator(badger.DefaultIteratorOptions)
	defer it.Close()

	prefix := []byte(path.Join(linkRootKey, ""))
	out := make(map[string]string)
	for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
		item := it.Item()
		k := string(item.Key())
		val, err := item.ValueCopy(nil)
		if err != nil {
			return nil, err
		}

		newpath := k[len(linkRootKey)+1:]
		if newpath == "" {
			continue
		}
		out[newpath] = string(val)
	}

	return out, nil
}

func (l *DB) SaveInfo(hash string, info []byte) error {
	return l.save(path.Join(infoRootKey, hash), info)
}

func (l *DB) LoadInfo(hash string) ([]byte, bool) {
	var info []byte
	err := l.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(path.Join(infoRootKey, hash)))
		if err != nil {
			return err
		}
		info, err = item.ValueCopy(nil)
		return err
	})
	return info, err == nil
}

func (l *DB) ForgetInfo(hash string) error {
	return l.forget(path.Join(infoRootKey, hash))
}

func (l *DB) SavePeers(hash string, addrs []string) error {
	return l.save(path.Join(peersRootKey, hash), []byte(strings.Join(addrs, "\n")))
}

func (l *DB) LoadPeers(hash string) []string {
	var addrs []string
	_ = l.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(path.Join(peersRootKey, hash)))
		if err != nil {
			return err
		}
		return item.Value(func(v []byte) error {
			if len(v) > 0 {
				addrs = strings.Split(string(v), "\n")
			}
			return nil
		})
	})
	return addrs
}

func (l *DB) ForgetPeers(hash string) error {
	return l.forget(path.Join(peersRootKey, hash))
}

func (l *DB) SaveUnlisted(hash string, paths []string) error {
	val, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	return l.save(path.Join(unlistedRootKey, hash), val)
}

func (l *DB) LoadUnlisted(hash string) ([]string, error) {
	var paths []string
	err := l.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(path.Join(unlistedRootKey, hash)))
		if errors.Is(err, badger.ErrKeyNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return item.Value(func(v []byte) error { return json.Unmarshal(v, &paths) })
	})
	return paths, err
}

func (l *DB) ForgetUnlisted(hash string) error {
	return l.forget(path.Join(unlistedRootKey, hash))
}

func (l *DB) SaveAdded(hash string, at time.Time) error {
	return l.save(path.Join(addedRootKey, hash), []byte(at.UTC().Format(time.RFC3339)))
}

func (l *DB) ListAdded() (map[string]time.Time, error) {
	out := map[string]time.Time{}
	err := l.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		prefix := []byte(addedRootKey + "/")
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			h := string(it.Item().Key()[len(prefix):])
			err := it.Item().Value(func(v []byte) error {
				at, err := time.Parse(time.RFC3339, string(v))
				if err != nil {
					l.log.Warn().Err(err).Str(dlog.KeyHash, h).Msg("skipping when a torrent was added")
					return nil
				}
				out[h] = at
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

func (l *DB) ForgetAdded(hash string) error {
	return l.forget(path.Join(addedRootKey, hash))
}

func (l *DB) SaveKeep(hash string, record []byte) error {
	return l.save(path.Join(keepRootKey, hash), record)
}

func (l *DB) ListKeeps() (map[string][]byte, error) {
	out := map[string][]byte{}
	err := l.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		prefix := []byte(keepRootKey + "/")
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			v, err := it.Item().ValueCopy(nil)
			if err != nil {
				return err
			}
			out[string(it.Item().Key()[len(prefix):])] = v
		}
		return nil
	})
	return out, err
}

func (l *DB) ForgetKeep(hash string) error {
	return l.forget(path.Join(keepRootKey, hash))
}

func (l *DB) SavedHashes() ([]string, error) {
	var hashes []string
	err := l.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()
		for _, root := range []string{infoRootKey, peersRootKey, unlistedRootKey, addedRootKey, keepRootKey} {
			prefix := []byte(root + "/")
			for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
				h := string(it.Item().Key()[len(prefix):])
				if !slices.Contains(hashes, h) {
					hashes = append(hashes, h)
				}
			}
		}
		return nil
	})
	return hashes, err
}

func (l *DB) Close() error {
	l.closeOnce.Do(func() {
		if l.close != nil {
			close(l.close)
		}
		l.closeErr = l.db.Close()
	})
	return l.closeErr
}
