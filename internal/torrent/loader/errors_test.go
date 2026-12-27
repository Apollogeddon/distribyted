package loader

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/config"
)

const (
	hashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func magnet(h string) string { return "magnet:?xt=urn:btih:" + h }

func memoryDB(t testing.TB) *DB {
	t.Helper()
	db, err := NewDB("")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// Removing a torrent from one route touches no other route, torrent or link.
func TestDB_RemoveOnlyWhatIsNamed(t *testing.T) {
	db := memoryDB(t)
	require.NoError(t, db.AddMagnet("films", magnet(hashA)))
	require.NoError(t, db.AddMagnet("films2", magnet(hashA)))
	require.NoError(t, db.AddMagnet("films", magnet(hashB)))
	require.NoError(t, db.AddLink("/films/a", "/library/a"))
	require.NoError(t, db.AddLink("/films/a", "/library/a2"))

	for _, bad := range [][2]string{{"../films", hashA}, {"films", "zz"}, {"films", ""}} {
		_, err := db.RemoveFromHash(bad[0], bad[1])
		require.Error(t, err, bad)
	}
	gone, err := db.RemoveFromHash("film", hashA)
	require.NoError(t, err)
	require.False(t, gone)

	gone, err = db.RemoveFromHash("films", hashA)
	require.NoError(t, err)
	require.True(t, gone)
	require.NoError(t, db.RemoveLink("/library/a"))
	require.NoError(t, db.RemoveLink("/library"))

	left, err := db.ListMagnets()
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"films2": {magnet(hashA)}, "films": {magnet(hashB)}}, left)
	links, err := db.ListLinks()
	require.NoError(t, err)
	require.Equal(t, map[string]string{"library/a2": "/films/a"}, links)
}

// A store that has closed says so, rather than looking empty: an empty one would have the
// caller take every torrent for removed.
func TestDB_ClosedStoreFails(t *testing.T) {
	db := memoryDB(t)
	require.NoError(t, db.AddMagnet("films", magnet(hashA)))
	require.NoError(t, db.Close())
	require.NoError(t, db.Close(), "closing twice is fine")

	for name, op := range map[string]func() error{
		"AddMagnet":      func() error { return db.AddMagnet("films", magnet(hashB)) },
		"RemoveFromHash": func() error { _, err := db.RemoveFromHash("films", hashA); return err },
		"RoutesOf":       func() error { _, err := db.RoutesOf(hashA); return err },
		"AddLink":        func() error { return db.AddLink("/a", "/b") },
		"GetLink":        func() error { _, _, err := db.GetLink("/b"); return err },
		"RemoveLink":     func() error { return db.RemoveLink("/b") },
		"SaveInfo":       func() error { return db.SaveInfo(hashA, nil) },
		"ForgetInfo":     func() error { return db.ForgetInfo(hashA) },
		"SavePeers":      func() error { return db.SavePeers(hashA, nil) },
		"ForgetPeers":    func() error { return db.ForgetPeers(hashA) },
		"SaveUnlisted":   func() error { return db.SaveUnlisted(hashA, nil) },
		"LoadUnlisted":   func() error { _, err := db.LoadUnlisted(hashA); return err },
		"ForgetUnlisted": func() error { return db.ForgetUnlisted(hashA) },
		"SaveAdded":      func() error { return db.SaveAdded(hashA, time.Now()) },
		"ListAdded":      func() error { _, err := db.ListAdded(); return err },
		"ForgetAdded":    func() error { return db.ForgetAdded(hashA) },
		"SavedHashes":    func() error { _, err := db.SavedHashes(); return err },
	} {
		require.Error(t, op(), name)
	}
	_, ok := db.LoadInfo(hashA)
	require.False(t, ok)
}

func TestDB_UnreadableAddedDateIsSkipped(t *testing.T) {
	db := memoryDB(t)
	require.NoError(t, db.SaveAdded(hashA, time.Unix(1000, 0)))
	require.NoError(t, db.db.Update(func(txn *badger.Txn) error {
		return txn.Set([]byte(addedRootKey+"/"+hashB), []byte("yesterday"))
	}))
	added, err := db.ListAdded()
	require.NoError(t, err)
	require.Len(t, added, 1)
	require.True(t, added[hashA].Equal(time.Unix(1000, 0)))
}

func TestNewDB_PathTaken(t *testing.T) {
	p := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(p, nil, 0o600))
	_, err := NewDB(p)
	require.Error(t, err)
}

// A route's folder that isn't there fails the listing: taken for empty, its torrents would
// be missing from the mount without a word.
func TestFolder_MissingFolderFails(t *testing.T) {
	dir := t.TempDir()
	f := NewFolder([]*config.Route{{Name: "none"}, {Name: "films", TorrentFolder: filepath.Join(dir, "gone")}})
	_, err := f.ListMagnets()
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = f.ListTorrentPaths()
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestFolder_SubfoldersAndBlankFiles(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "2024")
	require.NoError(t, os.MkdirAll(sub, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "blank.magnet"), []byte(" \n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "a.magnet"), []byte(magnet(hashA)+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "a.torrent"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "notes.txt"), []byte(magnet(hashB)), 0o600))
	f := NewFolder([]*config.Route{{Name: "none"}, {Name: "films", TorrentFolder: dir}})
	m, err := f.ListMagnets()
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"films": {magnet(hashA)}}, m)
	p, err := f.ListTorrentPaths()
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"films": {filepath.Join(sub, "a.torrent")}}, p)
}

// Whatever route and magnet arrive, what's saved is what's listed and can be removed again,
// and a refused one leaves nothing.
func FuzzDB_AddMagnet(f *testing.F) {
	f.Add("films", magnet(hashA))
	f.Add("films", magnet(strings.ToUpper(hashA))+"&dn=A+film&tr=udp://t.example:80")
	f.Add("..", magnet(hashA))
	f.Add("a/b", magnet(hashA))
	f.Add("films", "magnet:?xt=urn:btih:short")
	f.Add("films", "http://example.com/a.torrent")
	f.Add("", "")
	db := memoryDB(f)
	f.Fuzz(func(t *testing.T, route, m string) {
		err := db.AddMagnet(route, m)
		list, lerr := db.ListMagnets()
		require.NoError(t, lerr)
		if err != nil {
			require.Empty(t, list)
			return
		}
		require.Equal(t, map[string][]string{route: {m}}, list)
		hashes := map[string]bool{}
		require.NoError(t, db.db.View(func(txn *badger.Txn) error {
			it := txn.NewIterator(badger.DefaultIteratorOptions)
			defer it.Close()
			for it.Rewind(); it.Valid(); it.Next() {
				hashes[string(it.Item().Key())[len(routeRootKey)+1:][:40]] = true
			}
			return nil
		}))
		require.Len(t, hashes, 1)
		for h := range hashes {
			routes, err := db.RoutesOf(h)
			require.NoError(t, err)
			require.Equal(t, []string{route}, routes)
			gone, err := db.RemoveFromHash(route, h)
			require.NoError(t, err)
			require.True(t, gone)
		}
	})
}
