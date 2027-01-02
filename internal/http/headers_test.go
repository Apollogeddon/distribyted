package http

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

func TestBrowsersAreToldWhatAnswersMayDo(t *testing.T) {
	conf := authedConf()
	conf.HTTPGlobal.HTTPFS, conf.HTTPGlobal.DisableAuth = true, true
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "page.html"), []byte("<script>alert(1)</script>"), 0o600))
	r, err := NewHandler(nil, dtorrent.NewStats(), nil, nil, nil, http.Dir(dir), "", conf, "", nil)
	require.NoError(t, err)
	get := func(path string) http.Header {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, w.Code, path)
		require.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"), path)
		require.Equal(t, "DENY", w.Header().Get("X-Frame-Options"), path)
		return w.Header()
	}
	page := get("/login").Get("Content-Security-Policy")
	require.Contains(t, page, "script-src 'self';")
	require.Contains(t, page, "frame-ancestors 'none'")
	// a web page in a torrent can't run anything as whoever is signed in
	file := get("/fs/page.html").Get("Content-Security-Policy")
	require.Contains(t, file, "sandbox allow-same-origin;")
	require.NotContains(t, file, "script")
}

// An htmx filter or hx-on runs as code, which the policy refuses without saying so on the page.
func TestPagesHaveNoCodeInTheMarkup(t *testing.T) {
	pages, err := filepath.Glob("*.templ")
	require.NoError(t, err)
	require.NotEmpty(t, pages)
	code := regexp.MustCompile(`hx-trigger="[^"]*\[|hx-on|hx-vals="?js:|\son[a-z]+=|<script>|<style`)
	for _, p := range pages {
		b, err := os.ReadFile(p)
		require.NoError(t, err)
		require.Empty(t, code.FindAllString(string(b), -1), p)
	}
}
