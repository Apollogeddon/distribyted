package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"

	"github.com/Apollogeddon/distribyted/internal/config"
	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockTorrentService struct {
	fakeFiles
	addMagnetFunc          func(r, m string) error
	addTorrentMetaInfoFunc func(r string, mi *metainfo.MetaInfo) error
	removeFromHashFunc     func(r, h string) error
	removeFromHashOnlyFunc func(h string) error
	listLinksFunc          func() (map[string]string, error)
	removeLinkFunc         func(path string) error
	findPeersFunc          func(h string) error
	setLocationFunc        func(hashes []string, location string) error
	removeWithFilesFunc    func(h string) error
	removedFor             []string // the routes RemoveFor was given
	retried, stopped       []string
	streamed               []string
	paused, resumed        []string
	pauseErr               error
	routes                 map[string][]string
}

func (m *mockTorrentService) SetLocation(hashes []string, location string) error {
	return m.setLocationFunc(hashes, location)
}

func (m *mockTorrentService) RemoveFor(route, h string, files bool) error {
	m.removedFor = append(m.removedFor, route)
	if files {
		return m.removeWithFilesFunc(h)
	}
	return m.removeFromHashOnlyFunc(h)
}

func (m *mockTorrentService) Pause(hashes []string) error {
	m.paused = append(m.paused, hashes...)
	return m.pauseErr
}

func (m *mockTorrentService) Resume(hashes []string) error {
	m.resumed = append(m.resumed, hashes...)
	return m.pauseErr
}

func (m *mockTorrentService) RetryKeep(h string) error {
	m.retried = append(m.retried, h)
	return nil
}

func (m *mockTorrentService) StopKeep(h string) error {
	m.stopped = append(m.stopped, h)
	return nil
}

func (m *mockTorrentService) Stream(h, route string) error {
	m.streamed = append(m.streamed, h+" "+route)
	return nil
}

func (m *mockTorrentService) RoutesOf(h string) []string { return m.routes[h] }

func (m *mockTorrentService) FindPeers(h string) error {
	return m.findPeersFunc(h)
}

func (m *mockTorrentService) AddMagnet(r, magnet string) error {
	return m.addMagnetFunc(r, magnet)
}

func (m *mockTorrentService) AddTorrentMetaInfo(r string, mi *metainfo.MetaInfo) error {
	return m.addTorrentMetaInfoFunc(r, mi)
}

func (m *mockTorrentService) RemoveFromHash(r, h string) error {
	return m.removeFromHashFunc(r, h)
}

func (m *mockTorrentService) ListLinks() (map[string]string, error) {
	return m.listLinksFunc()
}

func (m *mockTorrentService) RemoveLink(path string) error {
	return m.removeLinkFunc(path)
}

type mockLinkFs struct {
	linkFunc    func(oldpath, newpath string) error
	removeFunc  func(path string) error
	readDirFunc func(path string) (map[string]dfs.File, error)
	renameFunc  func(oldpath, newpath string) error
	mkdirFunc   func(path string) error
	isOwnedFunc func(path string) bool
}

func (m *mockLinkFs) Link(oldpath, newpath string) error {
	return m.linkFunc(oldpath, newpath)
}

func (m *mockLinkFs) ReadDir(path string) (map[string]dfs.File, error) {
	if m.readDirFunc == nil {
		return nil, os.ErrNotExist
	}
	return m.readDirFunc(path)
}

func (m *mockLinkFs) Rename(oldpath, newpath string) error {
	if m.renameFunc == nil {
		return nil
	}
	return m.renameFunc(oldpath, newpath)
}

func (m *mockLinkFs) Mkdir(path string) error {
	if m.mkdirFunc == nil {
		return nil
	}
	return m.mkdirFunc(path)
}

func (m *mockLinkFs) IsOwned(path string) bool {
	if m.isOwnedFunc == nil {
		return false
	}
	return m.isOwnedFunc(path)
}

func (m *mockLinkFs) Remove(path string) error {
	return m.removeFunc(path)
}

func TestApiStatusHandler(t *testing.T) {
	ss := dtorrent.NewStats()
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{
			Port:        4444,
			IP:          "0.0.0.0",
			HTTPFS:      false,
			DisableAuth: true,
		},
	}

	r, err := NewHandler(nil, ss, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/status", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var response map[string]interface{}
	err = json.Unmarshal(w.Body.Bytes(), &response)
	assert.NoError(t, err)

	assert.Contains(t, response, "cacheItems")
	assert.Contains(t, response, "torrentStats")
}

func TestApiServersHandler(t *testing.T) {
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/servers", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestApiRoutesHandler(t *testing.T) {
	ss := dtorrent.NewStats()
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, ss, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/routes", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestApiAddTorrentHandler(t *testing.T) {
	mockSvc := &mockTorrentService{
		addMagnetFunc: func(r, m string) error {
			assert.Equal(t, "test-route", r)
			assert.Equal(t, "test-magnet", m)
			return nil
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	body, _ := json.Marshal(RouteAdd{Magnet: "test-magnet"})
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/routes/test-route/torrent", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

type CloseNotifyingRecorder struct {
	*httptest.ResponseRecorder
}

func (c *CloseNotifyingRecorder) CloseNotify() <-chan bool {
	return make(<-chan bool)
}

func TestApiLogHandler(t *testing.T) {
	tmpfile, err := os.CreateTemp("", "testlog")
	assert.NoError(t, err)
	defer func() { _ = os.Remove(tmpfile.Name()) }()

	content := "test log content"
	_, err = tmpfile.WriteString(content)
	assert.NoError(t, err)
	_ = tmpfile.Close()

	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, nil, nil, nil, nil, nil, tmpfile.Name(), conf, "", nil)
	assert.NoError(t, err)

	w := &CloseNotifyingRecorder{httptest.NewRecorder()}
	req, _ := http.NewRequest(http.MethodGet, "/api/log", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, content, w.Body.String())
}

func TestApiAddTorrentHandlerInvalidJson(t *testing.T) {
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/routes/test-route/torrent", strings.NewReader("invalid json"))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestApiDelTorrentHandler(t *testing.T) {
	mockSvc := &mockTorrentService{
		removeFromHashFunc: func(r, h string) error {
			assert.Equal(t, "test-route", r)
			assert.Equal(t, "test-hash", h)
			return nil
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodDelete, "/api/routes/test-route/torrent/test-hash", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestApiListLinksHandler(t *testing.T) {
	// loader.DB.ListLinks strips the leading "/" from its map keys (a
	// pre-existing quirk of how it parses its storage-key prefix); the
	// handler must normalize this back so the API's output paths are usable
	// (e.g. as-is against ContainerFs, or round-tripped into DELETE).
	mockSvc := &mockTorrentService{
		listLinksFunc: func() (map[string]string, error) {
			return map[string]string{
				"library/z-movie.mkv": "/downloads/z-movie.mkv",
				"library/a-movie.mkv": "/downloads/a-movie.mkv",
				"some/dir":            "/",
			}, nil
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/links", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var links []Link
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &links))
	require.Len(t, links, 3)

	// sorted by NewPath
	assert.Equal(t, "/library/a-movie.mkv", links[0].NewPath)
	assert.Equal(t, "/downloads/a-movie.mkv", links[0].OldPath)
	assert.False(t, links[0].IsDir)

	assert.Equal(t, "/library/z-movie.mkv", links[1].NewPath)
	assert.False(t, links[1].IsDir)

	assert.Equal(t, "/some/dir", links[2].NewPath)
	assert.True(t, links[2].IsDir)
}

func TestApiListLinksHandler_Empty(t *testing.T) {
	mockSvc := &mockTorrentService{
		listLinksFunc: func() (map[string]string, error) {
			return map[string]string{}, nil
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/links", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "[]", w.Body.String())
}

func TestApiListLinksHandler_ResolvesRoute(t *testing.T) {
	mockSvc := &mockTorrentService{
		listLinksFunc: func() (map[string]string, error) {
			return map[string]string{
				"library/movie.mkv":   "/downloads/movie.mkv",
				"library/unknown.mkv": "/somewhere-else/file.mkv",
				"some/dir":            "/",
			}, nil
		},
	}
	ss := dtorrent.NewStats()
	ss.AddRoute("downloads")
	ss.AddRoute("tv")
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, ss, mockSvc, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/links", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var links []Link
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &links))
	require.Len(t, links, 3)

	byNewPath := map[string]Link{}
	for _, l := range links {
		byNewPath[l.NewPath] = l
	}

	assert.Equal(t, "downloads", byNewPath["/library/movie.mkv"].Route)
	assert.Equal(t, "", byNewPath["/library/unknown.mkv"].Route, "no route matches a path outside any known route")
	assert.Equal(t, "", byNewPath["/some/dir"].Route, "directory links have no route")
}

func TestApiListLinksHandler_Error(t *testing.T) {
	mockSvc := &mockTorrentService{
		listLinksFunc: func() (map[string]string, error) {
			return nil, errors.New("db error")
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/links", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestApiAddLinkHandler(t *testing.T) {
	mockLfs := &mockLinkFs{
		linkFunc: func(oldpath, newpath string) error {
			assert.Equal(t, "/downloads/movie.mkv", oldpath)
			assert.Equal(t, "/library/movie.mkv", newpath)
			return nil
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	body, _ := json.Marshal(LinkAdd{OldPath: "/downloads/movie.mkv", NewPath: "/library/movie.mkv"})
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/links", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestApiAddLinkHandler_MissingField(t *testing.T) {
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	body, _ := json.Marshal(LinkAdd{OldPath: "/downloads/movie.mkv"})
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/links", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestApiAddLinkHandler_SourceNotFound(t *testing.T) {
	mockLfs := &mockLinkFs{
		linkFunc: func(oldpath, newpath string) error {
			return os.ErrNotExist
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	body, _ := json.Marshal(LinkAdd{OldPath: "/nope", NewPath: "/also-nope"})
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/links", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestApiAddLinkHandler_DestExists(t *testing.T) {
	mockLfs := &mockLinkFs{
		linkFunc: func(oldpath, newpath string) error {
			return os.ErrExist
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	body, _ := json.Marshal(LinkAdd{OldPath: "/a", NewPath: "/b"})
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/links", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusConflict, w.Code)
}

func TestApiDelLinkHandler(t *testing.T) {
	// Mock key matches real loader.DB.ListLinks behavior: no leading "/".
	mockSvc := &mockTorrentService{
		listLinksFunc: func() (map[string]string, error) {
			return map[string]string{"library/movie.mkv": "/downloads/movie.mkv"}, nil
		},
	}
	mockLfs := &mockLinkFs{
		removeFunc: func(path string) error {
			assert.Equal(t, "/library/movie.mkv", path)
			return nil
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodDelete, "/api/links/library/movie.mkv", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestApiDelLinkHandler_RootRejected(t *testing.T) {
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodDelete, "/api/links/", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// TestApiDelLinkHandler_OrphanedRecordSelfHeals is the regression test for
// the bug report: a link whose DB record survives (ListLinks still returns
// it) but whose ContainerFs tree entry is already gone (e.g. because the
// backing torrent's deletion cascaded via RemoveByHash before this fix
// shipped) must still be deletable from the UI, by reconciling the DB
// record directly instead of returning a 500 and leaving it stuck forever.
func TestApiDelLinkHandler_OrphanedRecordSelfHeals(t *testing.T) {
	removeLinkCalledWith := ""
	mockSvc := &mockTorrentService{
		listLinksFunc: func() (map[string]string, error) {
			return map[string]string{"library/movie.mkv": "/downloads/movie.mkv"}, nil
		},
		removeLinkFunc: func(path string) error {
			removeLinkCalledWith = path
			return nil
		},
	}
	mockLfs := &mockLinkFs{
		removeFunc: func(path string) error {
			return os.ErrNotExist
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodDelete, "/api/links/library/movie.mkv", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "/library/movie.mkv", removeLinkCalledWith)
}

// TestApiDelLinkHandler_OtherErrorsStillFail confirms the self-heal path is
// scoped to os.ErrNotExist specifically, not a blanket "always succeed" —
// any other error from lfs.Remove must still surface as a 500 and must not
// trigger the DB reconciliation path.
func TestApiDelLinkHandler_OtherErrorsStillFail(t *testing.T) {
	removeLinkCalled := false
	mockSvc := &mockTorrentService{
		listLinksFunc: func() (map[string]string, error) {
			return map[string]string{"library/movie.mkv": "/downloads/movie.mkv"}, nil
		},
		removeLinkFunc: func(path string) error {
			removeLinkCalled = true
			return nil
		},
	}
	mockLfs := &mockLinkFs{
		removeFunc: func(path string) error {
			return errors.New("boom")
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodDelete, "/api/links/library/movie.mkv", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.False(t, removeLinkCalled)
}

func TestApiDelLinkHandler_UnknownPathNotFound(t *testing.T) {
	mockSvc := &mockTorrentService{
		listLinksFunc: func() (map[string]string, error) {
			return map[string]string{}, nil
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodDelete, "/api/links/not-a-link.txt", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestApiFsListHandler(t *testing.T) {
	f := dfs.NewMemoryFile([]byte("hello"))
	mockLfs := &mockLinkFs{
		readDirFunc: func(path string) (map[string]dfs.File, error) {
			assert.Equal(t, "/library", path)
			return map[string]dfs.File{"movie.mkv": f}, nil
		},
		isOwnedFunc: func(path string) bool {
			return path == "/library/movie.mkv"
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/fs/library", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var entries []FSEntry
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &entries))
	require.Len(t, entries, 1)
	assert.Equal(t, "movie.mkv", entries[0].Name)
	assert.Equal(t, "/library/movie.mkv", entries[0].Path)
	assert.False(t, entries[0].IsDir)
	assert.Equal(t, int64(5), entries[0].Size)
	assert.True(t, entries[0].Owned)
}

func TestApiFsListHandler_NotFound(t *testing.T) {
	mockLfs := &mockLinkFs{
		readDirFunc: func(path string) (map[string]dfs.File, error) {
			return nil, os.ErrNotExist
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/fs/nope", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestApiFsDeleteHandler(t *testing.T) {
	mockLfs := &mockLinkFs{
		removeFunc: func(path string) error {
			assert.Equal(t, "/library/movie.mkv", path)
			return nil
		},
		isOwnedFunc: func(string) bool { return true },
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodDelete, "/api/fs/library/movie.mkv", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestApiFsDeleteHandler_RouteContentForbidden(t *testing.T) {
	// A route and the torrents inside it belong to the route, not to the user's own
	// folders and links, so the API must refuse to delete them, as it refuses to rename
	// them. The UI hides the button, but the API is reachable directly.
	mockLfs := &mockLinkFs{
		removeFunc: func(path string) error {
			t.Errorf("Remove(%q) called for route content", path)
			return nil
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	for _, p := range []string{"/multimedia", "/multimedia/Some.Torrent/movie.mkv"} {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodDelete, "/api/fs"+p, nil)
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusForbidden, w.Code, p)
	}
}

func TestApiFsDeleteHandler_NotFound(t *testing.T) {
	mockLfs := &mockLinkFs{
		removeFunc:  func(string) error { return os.ErrNotExist },
		isOwnedFunc: func(string) bool { return true },
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodDelete, "/api/fs/library/gone.mkv", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestApiFsMkdirHandler(t *testing.T) {
	mockLfs := &mockLinkFs{
		mkdirFunc: func(path string) error {
			assert.Equal(t, "/library/new-folder", path)
			return nil
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	body, _ := json.Marshal(MkdirRequest{Path: "/library/new-folder"})
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/fs/mkdir", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestApiFsRenameHandler_RejectsUnownedPath(t *testing.T) {
	mockLfs := &mockLinkFs{
		isOwnedFunc: func(path string) bool { return false },
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	body, _ := json.Marshal(RenameRequest{OldPath: "/downloads/movie.mkv", NewPath: "/downloads/movie2.mkv"})
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/fs/rename", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestApiFsRenameHandler(t *testing.T) {
	mockLfs := &mockLinkFs{
		isOwnedFunc: func(path string) bool { return true },
		renameFunc: func(oldpath, newpath string) error {
			assert.Equal(t, "/library/old.mkv", oldpath)
			assert.Equal(t, "/library/new.mkv", newpath)
			return nil
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", mockLfs)
	assert.NoError(t, err)

	body, _ := json.Marshal(RenameRequest{OldPath: "/library/old.mkv", NewPath: "/library/new.mkv"})
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/fs/rename", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestQBitTorrentsAddHandler(t *testing.T) {
	mockSvc := &mockTorrentService{
		addMagnetFunc: func(r, m string) error {
			assert.Equal(t, "torrents", r)
			assert.Equal(t, "test-magnet", m)
			return nil
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/v2/torrents/add", strings.NewReader("urls=test-magnet"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "Ok.", w.Body.String())
}

func TestQBitTorrentsDeleteHandler(t *testing.T) {
	mockSvc := &mockTorrentService{
		removeFromHashOnlyFunc: func(h string) error {
			assert.Equal(t, "test-hash", h)
			return nil
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/v2/torrents/delete", strings.NewReader("hashes=test-hash"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "Ok.", w.Body.String())
}

// Like qBittorrent, deleting skips the hashes that aren't here and answers 200. A torrent that
// can't be removed is still an error, once the others have been.
func TestQBitTorrentsDeleteHandler_MissingAndFailing(t *testing.T) {
	gone := fmt.Errorf("%w: gone", dtorrent.ErrTorrentNotFound)
	for _, c := range []struct {
		hashes  string
		status  int
		removed []string
	}{
		{hashes: "gone", status: http.StatusOK},
		{hashes: "gone|a|gone|B", status: http.StatusOK, removed: []string{"a", "b"}},
		{hashes: "a|broken|gone|b", status: http.StatusInternalServerError, removed: []string{"a", "b"}},
		{hashes: "", status: http.StatusOK},
		{hashes: "all", status: http.StatusInternalServerError}, // not supported, so not claimed
	} {
		var removed []string
		s := &mockTorrentService{removeFromHashOnlyFunc: func(h string) error {
			switch h {
			case "gone", "all":
				return gone
			case "broken":
				return errors.New("disk full")
			}
			removed = append(removed, h)
			return nil
		}}
		r, err := NewHandler(nil, nil, s, nil, nil, nil, "", routesConf(), "", nil)
		require.NoError(t, err)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, postForm("/api/v2/torrents/delete", url.Values{"hashes": {c.hashes}}))
		require.Equal(t, c.status, w.Code, c.hashes)
		require.Equal(t, c.removed, removed, c.hashes)
	}
}

func TestApiAddTorrentHandlerError(t *testing.T) {
	mockSvc := &mockTorrentService{
		addMagnetFunc: func(r, m string) error {
			return errors.New("add error")
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	body, _ := json.Marshal(RouteAdd{Magnet: "test-magnet"})
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/routes/test-route/torrent", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestQBitCategoryIsolation(t *testing.T) {
	// Each NewHandler call must use its own categoryStore; categories added to
	// one handler must not be visible in another (the old package-level global
	// caused test pollution and inter-instance leakage in production).
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r1, err := NewHandler(nil, dtorrent.NewStats(), nil, nil, nil, nil, "", conf, "/fuse", nil)
	require.NoError(t, err)
	r2, err := NewHandler(nil, dtorrent.NewStats(), nil, nil, nil, nil, "", conf, "/fuse", nil)
	require.NoError(t, err)

	// Add a category to r1 only
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/v2/torrents/createCategory", strings.NewReader("category=isolated-cat"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r1.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	// r2 must not see that category
	w = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodGet, "/api/v2/torrents/categories", nil)
	r2.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	resp := make(map[string]interface{})
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.NotContains(t, resp, "isolated-cat", "category stores must not be shared between handler instances")
}

func TestQBitTorrentsCategoriesFlow(t *testing.T) {
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, dtorrent.NewStats(), nil, nil, nil, nil, "", conf, "/fuse", nil)
	assert.NoError(t, err)

	// Create category
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/v2/torrents/createCategory", strings.NewReader("category=new-cat"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)

	// List categories
	w = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodGet, "/api/v2/torrents/categories", nil)
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)

	resp := make(map[string]interface{})
	err = json.Unmarshal(w.Body.Bytes(), &resp)
	assert.NoError(t, err)
	assert.Contains(t, resp, "new-cat")

	// Remove category
	w = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodPost, "/api/v2/torrents/removeCategories", strings.NewReader("categories=new-cat"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)

	// Verify removed
	w = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodGet, "/api/v2/torrents/categories", nil)
	r.ServeHTTP(w, req)
	resp2 := make(map[string]interface{})
	err = json.Unmarshal(w.Body.Bytes(), &resp2)
	assert.NoError(t, err)
	assert.NotContains(t, resp2, "new-cat")
}

type mockTorrent struct {
	hash  metainfo.Hash
	name  string
	stats torrent.TorrentStats
}

func (m *mockTorrent) InfoHash() metainfo.Hash { return m.hash }
func (m *mockTorrent) Info() *metainfo.Info    { return nil }
func (m *mockTorrent) GotInfo() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
func (m *mockTorrent) Files() []*torrent.File                 { return nil }
func (m *mockTorrent) Name() string                           { return m.name }
func (m *mockTorrent) PieceStateRuns() torrent.PieceStateRuns { return nil }
func (m *mockTorrent) Stats() torrent.TorrentStats            { return m.stats }
func (m *mockTorrent) Drop()                                  {}
func (m *mockTorrent) DownloadPieces(int, int)                {}
func (m *mockTorrent) SetPriority(int, torrent.PiecePriority) {}

func TestQBitTorrentsInfoWithData(t *testing.T) {
	ss := dtorrent.NewStats()
	hash := metainfo.NewHashFromHex("0123456789abcdef0123456789abcdef01234567")
	mt := &mockTorrent{
		hash: hash,
		name: "test-torrent",
	}
	ss.Add("test-category", mt)

	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, ss, nil, nil, nil, nil, "", conf, "/fuse", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/v2/torrents/info", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp []qBitTorrent
	err = json.Unmarshal(w.Body.Bytes(), &resp)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(resp))
	assert.Equal(t, hash.String(), resp[0].Hash)
	assert.Equal(t, "test-torrent", resp[0].Name)
	assert.Equal(t, "test-category", resp[0].Category)
	assert.Equal(t, "metaDL", resp[0].State)
}

func TestQBitTransferInfoWithData(t *testing.T) {
	ss := dtorrent.NewStats()
	hash := metainfo.NewHashFromHex("0123456789abcdef0123456789abcdef01234567")

	// mock anacrolix stats
	astats := torrent.TorrentStats{}
	// Use Add method for anacrolix/torrent.Count
	astats.BytesReadData.Add(1024)
	astats.BytesWrittenData.Add(512)

	mt := &mockTorrent{
		hash:  hash,
		name:  "test-torrent",
		stats: astats,
	}
	ss.Add("test-category", mt)

	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, ss, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/v2/transfer/info", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]interface{}
	err = json.Unmarshal(w.Body.Bytes(), &resp)
	assert.NoError(t, err)
	assert.Equal(t, float64(1024), resp["dl_info_data"])
	assert.Equal(t, float64(512), resp["up_info_data"])
}

func TestApiDelTorrentHandlerError(t *testing.T) {
	mockSvc := &mockTorrentService{
		removeFromHashFunc: func(r, h string) error {
			return errors.New("del error")
		},
	}
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}

	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodDelete, "/api/routes/test-route/torrent/test-hash", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestQBitWebapiVersionHandler(t *testing.T) {
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{
			Port:        4444,
			IP:          "0.0.0.0",
			HTTPFS:      false,
			DisableAuth: true,
		},
	}

	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/v2/app/webapiVersion", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "2.8.19", w.Body.String())
}

func TestQBitLoginHandler(t *testing.T) {
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/v2/auth/login", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "Ok.", w.Body.String())
}

func TestQBitAppVersionHandler(t *testing.T) {
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/v2/app/version", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "v4.3.5", w.Body.String())
}

func TestQBitAppPreferencesHandler(t *testing.T) {
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
		Torrent:    &config.TorrentGlobal{DisableIPv6: true},
	}
	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "/test/path", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/v2/app/preferences", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]interface{}
	err = json.Unmarshal(w.Body.Bytes(), &resp)
	assert.NoError(t, err)
	assert.Equal(t, "/test/path", resp["save_path"])
	assert.Equal(t, float64(4444), resp["web_ui_port"])
	assert.Equal(t, false, resp["ipv6_enabled"])
}

func TestQBitAppSetPreferencesHandler(t *testing.T) {
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/v2/app/setPreferences", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "Ok.", w.Body.String())
}

func TestQBitTransferInfoHandler(t *testing.T) {
	ss := dtorrent.NewStats()
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, ss, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/v2/transfer/info", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]interface{}
	err = json.Unmarshal(w.Body.Bytes(), &resp)
	assert.NoError(t, err)
	assert.Equal(t, "connected", resp["connection_status"])
}

func TestQBitTorrentsInfoHandler(t *testing.T) {
	ss := dtorrent.NewStats()
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, ss, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/v2/torrents/info", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp []interface{}
	err = json.Unmarshal(w.Body.Bytes(), &resp)
	assert.NoError(t, err)
	assert.Equal(t, 0, len(resp))
}

func TestQBitTorrentsCategoriesHandler(t *testing.T) {
	ss := dtorrent.NewStats()
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, ss, nil, nil, nil, nil, "", conf, "/fuse", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/v2/torrents/categories", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestQBitTorrentsCreateCategoryHandler(t *testing.T) {
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/v2/torrents/createCategory", strings.NewReader("category=test-cat"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestQBitTorrentsMockHandler(t *testing.T) {
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, nil, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/v2/torrents/addTags", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestWebHandlers(t *testing.T) {
	ss := dtorrent.NewStats()
	conf := &config.Root{
		HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true},
	}
	r, err := NewHandler(nil, ss, nil, nil, nil, nil, "", conf, "", nil)
	assert.NoError(t, err)

	paths := []string{"/", "/routes", "/setup", "/logs", "/servers"}
	for _, path := range paths {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, path, nil)
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	}
}

func TestQBitTorrentsAddHandler_TorrentFile(t *testing.T) {
	info := metainfo.Info{Name: "movie.mkv", PieceLength: 16384, Length: 1, Pieces: make([]byte, 20)}
	infoBytes, err := bencode.Marshal(info)
	require.NoError(t, err)
	mi := metainfo.MetaInfo{InfoBytes: infoBytes}
	var file bytes.Buffer
	require.NoError(t, mi.Write(&file))

	var added *metainfo.MetaInfo
	mockSvc := &mockTorrentService{
		addTorrentMetaInfoFunc: func(r string, got *metainfo.MetaInfo) error {
			assert.Equal(t, "tv", r)
			added = got
			return nil
		},
	}
	conf := &config.Root{HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true}}
	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	require.NoError(t, err)

	// the multipart upload Sonarr and Radarr send for indexers that serve .torrent files
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	require.NoError(t, mw.WriteField("category", "tv"))
	part, err := mw.CreateFormFile("torrents", "movie.torrent")
	require.NoError(t, err)
	_, err = part.Write(file.Bytes())
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v2/torrents/add", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "Ok.", w.Body.String())
	require.NotNil(t, added)
	require.Equal(t, mi.HashInfoBytes(), added.HashInfoBytes())
}

func TestQBitTorrentsAddHandler_NothingToAdd(t *testing.T) {
	conf := &config.Root{HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true}}
	r, err := NewHandler(nil, nil, &mockTorrentService{}, nil, nil, nil, "", conf, "", nil)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v2/torrents/add", strings.NewReader("category=tv"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)

	// answering Ok. here made Sonarr believe a grab succeeded that was never added
	require.Equal(t, "Fails.", w.Body.String())
}

// A request's torrents are added side by side: one after another, a request of several
// waited add_timeout for each one's metadata in turn.
func TestQBitTorrentsAddHandler_AddsSideBySide(t *testing.T) {
	var (
		mu      sync.Mutex
		added   []string
		running atomic.Int32
		most    atomic.Int32
	)
	mockSvc := &mockTorrentService{
		addMagnetFunc: func(r, m string) error {
			n := running.Add(1)
			defer running.Add(-1)
			for {
				old := most.Load()
				if n <= old || most.CompareAndSwap(old, n) {
					break
				}
			}
			time.Sleep(200 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			added = append(added, m)
			return nil
		},
	}
	conf := &config.Root{HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true}}
	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	require.NoError(t, err)

	var magnets []string
	for i := range 2 * maxAddsAtOnce {
		magnets = append(magnets, fmt.Sprintf("magnet-%d", i))
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v2/torrents/add",
		strings.NewReader(url.Values{"urls": {strings.Join(magnets, "\n")}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	start := time.Now()
	r.ServeHTTP(w, req)

	require.Equal(t, "Ok.", w.Body.String())
	require.ElementsMatch(t, magnets, added)
	require.Less(t, time.Since(start), time.Duration(len(magnets))*200*time.Millisecond/2)
	require.LessOrEqual(t, most.Load(), int32(maxAddsAtOnce), "at most maxAddsAtOnce at a time")
}

func TestQBitTorrentsAddHandler_RefusesAnOversizedRequest(t *testing.T) {
	mockSvc := &mockTorrentService{
		addTorrentMetaInfoFunc: func(string, *metainfo.MetaInfo) error {
			t.Error("nothing is added from an oversized request")
			return nil
		},
	}
	conf := &config.Root{HTTPGlobal: &config.HTTPGlobal{IP: "0.0.0.0", Port: 4444, DisableAuth: true}}
	r, err := NewHandler(nil, nil, mockSvc, nil, nil, nil, "", conf, "", nil)
	require.NoError(t, err)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("torrents", "huge.torrent")
	require.NoError(t, err)
	_, err = part.Write(make([]byte, maxAddBody+1))
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v2/torrents/add", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
}

// With several failed adds, the answer names the first in the request, however the adds finish.
func TestAddAll_ReportsTheFirstFailureInOrder(t *testing.T) {
	first, second := errors.New("first"), errors.New("second")
	succeeded, err := addAll([]func() error{
		func() error { time.Sleep(100 * time.Millisecond); return first },
		func() error { return nil },
		func() error { return second },
	})
	require.Equal(t, 1, succeeded)
	require.ErrorIs(t, err, first)
}
