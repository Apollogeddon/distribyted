package torrent

import (
	"errors"
	"os"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/Apollogeddon/distribyted/internal/torrent/loader"
)

var errDisk = errors.New("disk full")

// failingDB is a store whose methods named in fail return errDisk.
type failingDB struct {
	loader.LoaderAdder
	fail map[string]bool
}

func (d *failingDB) err(op string) error {
	if d.fail[op] {
		return errDisk
	}
	return nil
}

func (d *failingDB) AddMagnet(r, m string) error {
	return errors.Join(d.err("AddMagnet"), d.LoaderAdder.AddMagnet(r, m))
}

func (d *failingDB) RemoveFromHash(r, h string) (bool, error) {
	if err := d.err("RemoveFromHash"); err != nil {
		return false, err
	}
	return d.LoaderAdder.RemoveFromHash(r, h)
}

func (d *failingDB) RoutesOf(h string) ([]string, error) {
	if err := d.err("RoutesOf"); err != nil {
		return nil, err
	}
	return d.LoaderAdder.RoutesOf(h)
}

func (d *failingDB) ForgetInfo(string) error     { return d.err("Forget") }
func (d *failingDB) ForgetPeers(string) error    { return d.err("Forget") }
func (d *failingDB) ForgetUnlisted(string) error { return d.err("Forget") }
func (d *failingDB) ForgetAdded(string) error    { return d.err("Forget") }

func (d *failingDB) GetLink(p string) (string, bool, error) {
	if err := d.err("GetLink"); err != nil {
		return "", false, err
	}
	return d.LoaderAdder.GetLink(p)
}

func (d *failingDB) AddLink(oldpath, newpath string) error {
	if err := d.err("AddLink"); err != nil {
		return err
	}
	return d.LoaderAdder.AddLink(oldpath, newpath)
}

func (d *failingDB) ListLinks() (map[string]string, error) {
	if err := d.err("ListLinks"); err != nil {
		return nil, err
	}
	return d.LoaderAdder.ListLinks()
}

func (d *failingDB) SavedHashes() ([]string, error) {
	if err := d.err("SavedHashes"); err != nil {
		return nil, err
	}
	return d.LoaderAdder.SavedHashes()
}

// loadedFixture has the torrent in a route, over a store that can be made to fail.
func loadedFixture(t *testing.T) (*removeFixture, *failingDB) {
	t.Helper()
	f := newRemoveFixture(t, 60)
	db := &failingDB{LoaderAdder: f.db, fail: map[string]bool{}}
	f.svc.db = db
	close(f.t.gotInfo)
	require.NoError(t, f.svc.AddMagnet("films", removeMagnet))
	return f, db
}

// A torrent the store still has comes back at the next start, so it isn't half removed now.
func TestRemove_StoreFailsLeavesEverything(t *testing.T) {
	f, db := loadedFixture(t)
	db.fail["RemoveFromHash"] = true

	require.ErrorIs(t, f.svc.RemoveFromHashOnly(removeHash), errDisk)
	require.Equal(t, []string{"films"}, f.stats.GetRoutesFromHash(removeHash))
	require.Zero(t, f.t.drops)
	require.Empty(t, f.removed, "its links stay too")

	db.fail["RemoveFromHash"] = false
	require.NoError(t, f.svc.RemoveFromHashOnly(removeHash))
	f.requireGone(t)
}

// What's kept beside the torrent, such as its peers, doesn't stop it going.
func TestRemove_ForgettingFailsStillRemoves(t *testing.T) {
	f, db := loadedFixture(t)
	db.fail["Forget"] = true
	require.NoError(t, f.svc.RemoveFromHash("films", removeHash))
	f.requireGone(t)
	require.Equal(t, 1, f.t.drops)
	require.Equal(t, []string{removeHash}, f.removed)
}

func TestRemove_WrongRouteOrName(t *testing.T) {
	f, _ := loadedFixture(t)
	require.Error(t, f.svc.RemoveFromHash("shows", removeHash), "it isn't in that route")
	require.Error(t, f.svc.RemoveFromHash("../films", removeHash))
	require.Error(t, f.svc.RemoveFromHash("films", "not a hash"))
	require.Equal(t, []string{"films"}, f.stats.GetRoutesFromHash(removeHash))
	require.Zero(t, f.t.drops)
	require.Empty(t, f.removed)
}

// A failure to look the torrent up isn't an answer that there's none, which callers skip.
func TestRemove_LookupFailsIsNotNotFound(t *testing.T) {
	f, db := loadedFixture(t)
	db.fail["RoutesOf"] = true
	err := f.svc.RemoveFromHashOnly("aa" + removeHash[2:])
	require.ErrorIs(t, err, errDisk)
	require.NotErrorIs(t, err, ErrTorrentNotFound)
}

func TestAddMagnet_StoreFailureIsReported(t *testing.T) {
	f, db := loadedFixture(t)
	db.fail["AddMagnet"] = true
	require.ErrorIs(t, f.svc.AddMagnet("shows", removeMagnet), errDisk)
	mi := &metainfo.MetaInfo{InfoBytes: []byte("d4:name4:Filme")}
	f.svc.c.(*mockTorrentClient).addTorrentFunc = func(*metainfo.MetaInfo) (fs.Torrent, error) { return f.t, nil }
	require.ErrorIs(t, f.svc.AddTorrentMetaInfo("shows", mi), errDisk)
	require.Error(t, f.svc.AddMagnet("../out", removeMagnet))
	require.Error(t, f.svc.AddTorrentMetaInfo("../out", mi))
}

type errLoader struct{ magnets, paths error }

func (l errLoader) ListMagnets() (map[string][]string, error)      { return nil, l.magnets }
func (l errLoader) ListTorrentPaths() (map[string][]string, error) { return nil, l.paths }

func TestLoad_LoaderFails(t *testing.T) {
	for name, l := range map[string]errLoader{"magnets": {magnets: errDisk}, "files": {paths: errDisk}} {
		t.Run(name, func(t *testing.T) {
			_, err := newRemoveFixture(t, 1, l).svc.Load()
			require.ErrorIs(t, err, errDisk)
		})
	}
}

// Saved info is forgotten only when every torrent's hash is known: one listed but unreadable
// may be the one it's for.
func TestLoad_UnreadableMagnetForgetsNothing(t *testing.T) {
	other := "aa" + removeHash[2:]
	for name, c := range map[string]struct {
		magnets []string
		kept    bool
	}{
		"all readable": {[]string{removeMagnet}, false},
		"one isn't":    {[]string{removeMagnet, "magnet:?nothing"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRemoveFixture(t, 60, &MockLoader{Magnets: map[string][]string{"films": c.magnets}})
			close(f.t.gotInfo)
			require.NoError(t, f.db.SaveInfo(other, []byte("info")))
			_, err := f.svc.Load()
			require.NoError(t, err)
			_, kept := f.db.LoadInfo(other)
			require.Equal(t, c.kept, kept)
		})
	}
}

func TestLoad_StoreThatCantForgetStillLoads(t *testing.T) {
	for _, op := range []string{"SavedHashes", "Forget"} {
		t.Run(op, func(t *testing.T) {
			f, db := loadedFixture(t)
			require.NoError(t, f.db.SaveInfo("aa"+removeHash[2:], []byte("info")))
			db.fail[op] = true
			_, err := f.svc.Load()
			require.NoError(t, err)
			f.svc.loadWg.Wait()
			require.Equal(t, []string{"films"}, f.stats.GetRoutesFromHash(removeHash))
		})
	}
}

// The files go from the route it's removed from, and stay in the other.
func TestRemove_FilesGoFromThatRouteOnly(t *testing.T) {
	db, err := loader.NewDB("")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	c, magnet, hash := packClient(t, db)
	s := NewService(nil, db, NewStats(), c, 1, 1, true, false, nil)
	require.NoError(t, s.AddMagnet("tv", magnet))
	require.NoError(t, s.AddMagnet("other", magnet))

	require.NoError(t, s.RemoveFromHash("tv", hash))
	_, err = s.fss["/tv"].Open("/Pack/S1/E1.mkv")
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = s.fss["/other"].Open("/Pack/S1/E1.mkv")
	require.NoError(t, err)

	require.NoError(t, s.RemoveFromHash("other", hash))
	_, err = s.fss["/other"].Open("/Pack/S1/E1.mkv")
	require.ErrorIs(t, err, os.ErrNotExist)
}
