//go:build linux || darwin

package testenv

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Radarr and Sonarr can set the date of the files they import, which for a hard link is this one's too.
func TestKeep_KnowsAFileWhoseDateChanged(t *testing.T) {
	e := newSaveEnv(t)
	e.start()
	pack, e01, e02, _ := keepPack()
	hash := e.add("Pack", pack)
	// so that pieces are shared with a file that isn't there
	status, _ := e.post("filePrio", url.Values{"hash": {hash}, "id": {"2|3"}, "priority": {"0"}})
	require.Equal(t, http.StatusOK, status)
	e.setLocation(hash, e.folder)
	e.waitState(hash, "uploading")
	library := t.TempDir()
	link := func(name string) string {
		linked := filepath.Join(library, name)
		require.NoError(t, os.Link(filepath.Join(e.folder, "Pack", name), linked))
		require.NoError(t, os.Chtimes(linked, time.Unix(1e9, 0), time.Unix(1e9, 0)))
		return linked
	}
	one, two := link("E01.mkv"), link("E02.mkv")

	before := fetchedAll()
	e.requireStreams("Pack/E01.mkv", e01)
	e.stop()
	e.start()
	e.connect(hash)
	e.waitState(hash, "uploading")
	e.requireStreams("Pack/E02.mkv", e02)
	require.Equal(t, before, fetchedAll(), "it's the same file")

	// one that was changed, in the piece it shares with a file that's not there, isn't
	f, err := os.OpenFile(two, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{^e02[len(e02)-1]}, int64(len(e02)-1))
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{^e02[1<<20]}, 1<<20)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, os.Chtimes(two, time.Unix(2e9, 0), time.Unix(2e9, 0)))
	e.requireStreams("Pack/E02.mkv", e02)
	require.Greater(t, fetchedAll(), before)

	status, _ = e.post("delete", url.Values{"hashes": {hash}, "deleteFiles": {"true"}})
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, []string{"Pack/E02.mkv"}, e.onDisk())
	for _, name := range []string{one, two} {
		require.FileExists(t, name)
	}
	got, err := os.ReadFile(one)
	require.NoError(t, err)
	require.Equal(t, e01, got)
}

// Only a piece that a file left out shares was changed: it's kept whole elsewhere, which mustn't have
// this file taken for unchanged.
func TestKeep_DoesNotDeleteWhatChangedAtItsEdge(t *testing.T) {
	e := newKeepEnv(t)
	e.start()
	pack, e01, _, _ := keepPack()
	hash := e.add("Pack", pack)
	e.post("filePrio", url.Values{"hash": {hash}, "id": {"1|2|3"}, "priority": {"0"}})
	e.setLocation(hash, e.folder)
	e.waitState(hash, "uploading")
	f, err := os.OpenFile(filepath.Join(e.folder, "Pack", "E01.mkv"), os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{^e01[len(e01)-1]}, int64(len(e01)-1))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	e.post("delete", url.Values{"hashes": {hash}, "deleteFiles": {"true"}})
	require.Equal(t, []string{"Pack/E01.mkv"}, e.onDisk())
}
