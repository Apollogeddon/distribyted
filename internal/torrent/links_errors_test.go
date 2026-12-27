package torrent

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/fs"
)

func failLinks(e *linkEnv) *failingDB {
	db := &failingDB{LoaderAdder: e.db, fail: map[string]bool{}}
	e.svc.db = db
	return db
}

// A rename is saved as a new record before the old one goes, so a failure keeps the link.
func TestLinks_RenameThatCantBeSavedKeepsTheRecord(t *testing.T) {
	e := newLinkEnv(t)
	cfs, _ := e.boot()
	require.NoError(t, cfs.Link("/torrents/Film.2024/film.mkv", "/movies/a.mkv"))
	db := failLinks(e)

	for _, op := range []string{"AddLink", "GetLink"} {
		db.fail = map[string]bool{op: true}
		require.ErrorIs(t, e.svc.RenameLink("/movies/a.mkv", "/movies/b.mkv"), errDisk, op)
		v, ok := e.record("/movies/a.mkv")
		require.True(t, ok, op)
		require.Equal(t, "/torrents/Film.2024/film.mkv", v)
	}
}

// The mount goes on working when its changes can't be saved.
func TestLinks_UnsavedChangesStillShowInTheMount(t *testing.T) {
	e := newLinkEnv(t)
	cfs, _ := e.boot()
	db := failLinks(e)
	db.fail["AddLink"], db.fail["GetLink"] = true, true

	require.NoError(t, cfs.Mkdir("/movies/kept"))
	require.NoError(t, cfs.Link("/torrents/Film.2024/film.mkv", "/movies/a.mkv"))
	require.NoError(t, cfs.Rename("/movies/a.mkv", "/movies/b.mkv"))
	_, err := cfs.Open("/movies/b.mkv")
	require.NoError(t, err)
	require.ErrorIs(t, e.svc.AddLink("/torrents/Film.2024/film.mkv", "/movies/c.mkv"), errDisk)
}

func TestLinks_RemovedLinkStaysRemoved(t *testing.T) {
	e := newLinkEnv(t)
	cfs, _ := e.boot()
	require.NoError(t, cfs.Link("/torrents/Film.2024/film.mkv", "/movies/a.mkv"))
	require.NoError(t, cfs.Link("/torrents/Film.2024/film.mkv", "/movies/b.mkv"))
	require.NoError(t, cfs.Remove("/movies/a.mkv"))
	_, ok := e.record("/movies/a.mkv")
	require.False(t, ok)

	cfs, _ = e.boot()
	_, err := cfs.Open("/movies/a.mkv")
	require.Error(t, err)
	_, err = cfs.Open("/movies/b.mkv")
	require.NoError(t, err, "the other link is left alone")
}

// Records that lead back to each other end, rather than being followed forever.
func TestLinks_CycleEnds(t *testing.T) {
	e := newLinkEnv(t)
	require.NoError(t, e.db.AddLink("/movies/b", "/movies/a"))
	require.NoError(t, e.db.AddLink("/movies/a", "/movies/b"))
	_, r := e.boot()
	require.Equal(t, []string{"/movies/a", "/movies/b"}, r.Waiting())
}

func TestLinkRestorer_StoreFails(t *testing.T) {
	e := newLinkEnv(t)
	require.NoError(t, e.db.AddLink("/torrents/later/film.mkv", "/movies/later.mkv"))
	db := failLinks(e)
	cfs, err := fs.NewContainerFs(map[string]fs.Filesystem{"/torrents": e.route})
	require.NoError(t, err)

	db.fail["ListLinks"] = true
	require.ErrorIs(t, NewLinkRestorer(e.svc, cfs, time.Hour).Start(), errDisk)
	db.fail = map[string]bool{"GetLink": true}
	require.ErrorIs(t, NewLinkRestorer(e.svc, cfs, time.Hour).Start(), errDisk)

	// a record that can't be read for a moment isn't taken for a deleted one
	db.fail = map[string]bool{}
	r := NewLinkRestorer(e.svc, cfs, time.Hour)
	require.NoError(t, r.Start())
	require.NoError(t, e.route.Storage.Add(fs.NewMemoryFile([]byte("late")), "/later/film.mkv"))
	db.fail["GetLink"] = true
	r.retry()
	require.Equal(t, 1, r.Pending())
	db.fail["GetLink"] = false
	r.retry()
	require.Zero(t, r.Pending())
	_, err = cfs.Open("/movies/later.mkv")
	require.NoError(t, err)
}

// What can't be made again is passed over, and the rest is still restored.
func TestLinkRestorer_PathTakenByAFile(t *testing.T) {
	e := newLinkEnv(t)
	require.NoError(t, e.db.AddLink(FileRecord, "/torrents/Film.2024/film.mkv/note.txt"))
	require.NoError(t, e.db.AddLink(DirRecord, "/torrents/Film.2024/film.mkv/folder"))
	require.NoError(t, e.db.AddLink(FileRecord, "/library/note.txt"))
	cfs, r := e.boot()
	require.Zero(t, r.Pending())
	_, err := cfs.Open("/library/note.txt")
	require.NoError(t, err)
}

// A link inside a linked folder waits for the folder, which would otherwise be made as a
// plain one in the link's place.
func TestLinkRestorer_WaitsForTheFolderItIsIn(t *testing.T) {
	e := newLinkEnv(t)
	require.NoError(t, e.db.AddLink("/torrents/later/pack.zip", "/movies/pack.zip"))
	require.NoError(t, e.db.AddLink("/torrents/Film.2024/film.mkv", "/movies/pack.zip/extra.mkv"))
	cfs, r := e.boot()
	require.Equal(t, []string{"/movies/pack.zip", "/movies/pack.zip/extra.mkv"}, r.Waiting())
	_, err := cfs.Open("/movies/pack.zip")
	require.Error(t, err)
}

func TestLinkRestorer_Run(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := fs.NewMemory()
		db := &memoryLinks{links: map[string]string{"/movies/late.mkv": "/torrents/late.mkv"}}
		svc := NewService(nil, db, nil, nil, 1, 1, true, false, nil)
		cfs, err := fs.NewContainerFs(map[string]fs.Filesystem{"/torrents": route})
		require.NoError(t, err)
		r := NewLinkRestorer(svc, cfs, 10*time.Second)
		require.NoError(t, r.Start())
		require.False(t, r.Ready())

		stopped, stop := context.WithCancel(t.Context())
		stop()
		r.Run(stopped)
		require.Equal(t, 1, r.Pending())

		done := make(chan struct{})
		go func() { defer close(done); r.Run(t.Context()) }()
		time.Sleep(15 * time.Second)
		synctest.Wait()
		require.True(t, r.Ready(), "a link whose torrent doesn't load can't hold up the start for good")
		require.Equal(t, 1, r.Pending())

		require.NoError(t, route.Storage.Add(fs.NewMemoryFile([]byte("late")), "/late.mkv"))
		start := time.Now()
		r.Nudge()
		<-done
		require.Equal(t, restoreDebounce, time.Since(start), "a torrent being added has it tried at once")
		require.Zero(t, r.Pending())
	})
}

// memoryLinks is a store of link records alone, with no goroutines of its own.
type memoryLinks struct {
	MockLoaderAdder
	links map[string]string
}

func (m *memoryLinks) ListLinks() (map[string]string, error) { return m.links, nil }
func (m *memoryLinks) GetLink(p string) (string, bool, error) {
	v, ok := m.links[p]
	return v, ok, nil
}
