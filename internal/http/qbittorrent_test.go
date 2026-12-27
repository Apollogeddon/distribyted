package http

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Apollogeddon/distribyted/internal/torrent"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestQBitTorrentsMockEndpoints(t *testing.T) {
	// Set Gin to test mode
	gin.SetMode(gin.TestMode)

	// Setup a router with just the mock endpoints
	router := gin.New()
	router.POST("/api/v2/torrents/createCategory", qBitTorrentsMockHandler)
	router.POST("/api/v2/torrents/setCategory", qBitTorrentsMockHandler)
	router.POST("/api/v2/torrents/addTags", qBitTorrentsMockHandler)
	router.POST("/api/v2/torrents/pause", qBitTorrentsMockHandler)
	router.POST("/api/v2/torrents/resume", qBitTorrentsMockHandler)

	endpoints := []string{
		"/api/v2/torrents/createCategory",
		"/api/v2/torrents/setCategory",
		"/api/v2/torrents/addTags",
		"/api/v2/torrents/pause",
		"/api/v2/torrents/resume",
	}

	for _, endpoint := range endpoints {
		t.Run(endpoint, func(t *testing.T) {
			w := httptest.NewRecorder()
			req, _ := http.NewRequest(http.MethodPost, endpoint, nil)
			router.ServeHTTP(w, req)

			assert.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, "", w.Body.String())
		})
	}
}

type fakeFiles struct {
	files []torrent.TorrentFile
	err   error
}

func (f *fakeFiles) Files(string) ([]torrent.TorrentFile, error) { return f.files, f.err }

func (f *fakeFiles) ListFiles(_ string, numbers []int, listed bool) error {
	if f.err != nil {
		return f.err
	}
	for _, n := range numbers {
		f.files[n].Listed = listed
	}
	return nil
}

func TestQBitTorrentFiles(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := &fakeFiles{files: []torrent.TorrentFile{{Path: "Pack/E1.mkv", Size: 10, Listed: true}, {Path: "Pack/E2.mkv", Size: 20, Listed: true}}}
	router := gin.New()
	router.Any("/files", qBitTorrentsFilesHandler(s))
	router.POST("/filePrio", qBitTorrentsFilePrioHandler(s))
	call := func(path, form string) (int, string) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	code, _ := call("/filePrio", "hash=AB&id=0|1&priority=0")
	assert.Equal(t, http.StatusOK, code)
	code, _ = call("/filePrio", "hash=AB&id=1&priority=7")
	assert.Equal(t, http.StatusOK, code)
	code, body := call("/files", "hash=AB")
	assert.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `[{"index":0,"name":"Pack/E1.mkv","size":10,"progress":1,"priority":0,"availability":1},
		{"index":1,"name":"Pack/E2.mkv","size":20,"progress":1,"priority":1,"availability":1}]`, body)

	for _, form := range []string{"hash=AB&id=0", "hash=AB&id=0&priority=-1", "hash=AB&id=x&priority=0"} {
		code, _ = call("/filePrio", form)
		assert.Equal(t, http.StatusBadRequest, code, form)
	}
	for err, want := range map[error]int{torrent.ErrTorrentNotFound: 404, torrent.ErrNoMetadata: 409, torrent.ErrNoSuchFile: 409, errors.New("disk"): 500} {
		s.err = err
		code, _ = call("/filePrio", "hash=AB&id=0&priority=0")
		assert.Equal(t, want, code, err)
		code, _ = call("/files", "hash=AB")
		assert.Equal(t, want, code, err)
	}
}
