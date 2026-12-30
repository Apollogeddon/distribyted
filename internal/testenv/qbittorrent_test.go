package testenv

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"
)

// lonelyHash is a torrent that no peer has.
var lonelyHash = strings.Repeat("ab", 20)

func newQBitApp(t *testing.T) *TestApp {
	t.Helper()
	app, err := NewTestAppDHT()
	require.NoError(t, err)
	t.Cleanup(app.Close)
	return app
}

// packTorrent is the .torrent file of a pack with two files.
func packTorrent(t *testing.T) (metainfo.MetaInfo, []byte) {
	t.Helper()
	info, err := bencode.Marshal(metainfo.Info{
		Name:        "Paper Boats S01",
		PieceLength: 1 << 14,
		Pieces:      make([]byte, 20),
		Files:       []metainfo.FileInfo{{Path: []string{"E01.mkv"}, Length: 1000}, {Path: []string{"E02.mkv"}, Length: 2000}},
	})
	require.NoError(t, err)
	mi := metainfo.MetaInfo{InfoBytes: info}
	var file bytes.Buffer
	require.NoError(t, mi.Write(&file))
	return mi, file.Bytes()
}

// What Radarr and Sonarr ask for and act on, as raw requests, from the test of the connection to
// the import and the removal.
func TestQBittorrent_WhatRadarrAndSonarrRelyOn(t *testing.T) {
	app := newQBitApp(t)
	client, err := app.HTTPClient()
	require.NoError(t, err)
	call := func(method, path, contentType string, body io.Reader) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+app.HTTPAddr+"/api/v2"+path, body)
		require.NoError(t, err)
		req.Header.Set("Content-Type", contentType)
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		answer, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(answer)
	}
	get := func(path string, into any) {
		t.Helper()
		status, body := call(http.MethodGet, path, "", nil)
		require.Equal(t, http.StatusOK, status, body)
		require.NoError(t, json.Unmarshal([]byte(body), into))
	}
	post := func(path, contentType string, body io.Reader) {
		t.Helper()
		status, answer := call(http.MethodPost, path, contentType, body)
		require.Equal(t, http.StatusOK, status, answer)
		require.Equal(t, "Ok.", answer)
	}
	const formType = "application/x-www-form-urlencoded"
	type item struct {
		Hash, State, Category string
		Progress              float64
		SavePath              string `json:"save_path"`
		ContentPath           string `json:"content_path"`
	}

	// they choose parameters by the version, and read dht before sending a magnet
	_, version := call(http.MethodGet, "/app/webapiVersion", "", nil)
	require.Equal(t, "2.8.19", version)
	var prefs struct {
		DHT      bool   `json:"dht"`
		SavePath string `json:"save_path"`
	}
	get("/app/preferences", &prefs)
	require.True(t, prefs.DHT)
	require.Equal(t, "/fuse", prefs.SavePath)

	// a magnet without trackers, which waits for its metadata rather than having stalled
	post("/torrents/add", formType, strings.NewReader(url.Values{
		"urls": {"magnet:?xt=urn:btih:" + lonelyHash}, "category": {"shows"}, "paused": {"false"},
	}.Encode()))
	var list []item
	get("/torrents/info?category=shows", &list)
	require.Len(t, list, 1)
	require.Equal(t, lonelyHash, list[0].Hash)
	require.Equal(t, "metaDL", list[0].State)
	require.Zero(t, list[0].Progress)

	// a .torrent file
	mi, file := packTorrent(t)
	hash := mi.HashInfoBytes().HexString()
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	require.NoError(t, mw.WriteField("category", "films"))
	part, err := mw.CreateFormFile("torrents", "pack.torrent")
	require.NoError(t, err)
	_, err = part.Write(file)
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	post("/torrents/add", mw.FormDataContentType(), &form)

	// not complete while its files may be chosen, or they'd import those that are left out a moment later
	get("/torrents/info?category=films", &list)
	require.Len(t, list, 1)
	require.Equal(t, "downloading", list[0].State)
	require.Zero(t, list[0].Progress)
	require.NoError(t, app.Service.ListFiles(hash, []int{0, 1}, true))

	// complete, with a content path that isn't the save path, or they won't import it
	get("/torrents/info?category=films", &list)
	require.Equal(t, []item{{
		Hash: hash, State: "uploading", Category: "films", Progress: 1,
		SavePath: "/fuse/films", ContentPath: "/fuse/films/Paper Boats S01",
	}}, list)
	var categories map[string]struct{ SavePath string }
	get("/torrents/categories", &categories)
	require.Equal(t, "/fuse/films", categories["films"].SavePath)
	var files []struct{ Name string }
	get("/torrents/files?hash="+hash, &files)
	require.Equal(t, []struct{ Name string }{{"Paper Boats S01/E01.mkv"}, {"Paper Boats S01/E02.mkv"}}, files)

	// how Sonarr checks that a torrent has been added
	var properties struct {
		Hash        string
		SavePath    string `json:"save_path"`
		SeedingTime *int64 `json:"seeding_time"`
	}
	get("/torrents/properties?hash="+hash, &properties)
	require.Equal(t, hash, properties.Hash)
	require.Equal(t, "/fuse/films", properties.SavePath)
	require.NotNil(t, properties.SeedingTime)

	post("/torrents/delete", formType, strings.NewReader("deleteFiles=true&hashes="+hash))
	status, _ := call(http.MethodGet, "/torrents/properties?hash="+hash, "", nil)
	require.Equal(t, http.StatusNotFound, status)
}

// testdata/qbittorrent/client.py does the checks, with the library most Python tools for
// qBittorrent use. `task test:clients` installs the library and runs this.
func TestQBittorrent_PythonClient(t *testing.T) {
	if os.Getenv("DISTRIBYTED_INTEGRATION") == "" {
		t.Skip("needs Python and qbittorrent-api: run task test:clients")
	}
	app := newQBitApp(t)
	seeder, err := NewSeeder()
	require.NoError(t, err)
	t.Cleanup(seeder.Stop)

	content := bytes.Repeat([]byte("paper"), 1000)
	single, err := seeder.AddFile("Glass Harbour.mkv", content, "")
	require.NoError(t, err)
	// the magnet names its peer, so nothing needs a tracker
	single.Params = url.Values{"x.pe": {loopback(seeder.PeerAddr())}}

	mi, file := packTorrent(t)
	packFile := filepath.Join(t.TempDir(), "pack.torrent")
	require.NoError(t, os.WriteFile(packFile, file, 0o600))
	pack := mi.HashInfoBytes().HexString()

	args, err := json.Marshal(map[string]any{
		"url":           "http://" + app.HTTPAddr,
		"user":          app.Config.HTTPGlobal.User,
		"password":      app.Config.HTTPGlobal.Pass,
		"pack":          pack,
		"pack_file":     packFile,
		"pack_files":    []string{"Paper Boats S01/E01.mkv", "Paper Boats S01/E02.mkv"},
		"single":        single.InfoHash.HexString(),
		"single_magnet": single.String(),
		"lonely":        lonelyHash,
		"sizes":         map[string]int{pack: 3000, single.InfoHash.HexString(): len(content)},
	})
	require.NoError(t, err)

	python := cmp.Or(os.Getenv("DISTRIBYTED_PYTHON"), "python3")
	cmd := exec.CommandContext(t.Context(), python, "testdata/qbittorrent/client.py", string(args))
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	require.NoError(t, err)
}
