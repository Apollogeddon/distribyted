package http

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/config"
	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

// Every page marks its place in the bottom tabs, and one that shares its place leads to the
// others there, so each is at most two taps away.
func TestPhoneTabs(t *testing.T) {
	for _, item := range navItems {
		for _, active := range item.Pages {
			var b bytes.Buffer
			require.NoError(t, page("Test", active.Key).Render(t.Context(), &b))
			_, tabs, found := strings.Cut(b.String(), `<nav class="tabs"`)
			require.True(t, found)
			for _, other := range navItems {
				require.Contains(t, tabs, `href="`+other.Pages[0].Href+`"`)
			}
			require.Equal(t, 1, strings.Count(tabs, `aria-current="page"`), active.Label)

			b.Reset()
			require.NoError(t, subnav(active.Key).Render(context.WithValue(t.Context(), sharesFolders{}, true), &b))
			if len(item.Pages) == 1 {
				require.Empty(t, b.String())
				continue
			}
			for _, p := range item.Pages {
				require.Contains(t, b.String(), `href="`+p.Href+`"`)
			}
			require.Equal(t, 1, strings.Count(b.String(), `aria-current="page"`), active.Label)
		}
	}
}

// The links between a section's pages come straight after its heading, so what a page says
// under it, one line or three, can't move them.
func TestSectionHeader_LinksFollowTheHeading(t *testing.T) {
	for _, item := range navItems {
		if len(item.Pages) < 2 {
			continue
		}
		r, err := NewHandler(nil, dtorrent.NewStats(), nil, nil, nil, nil, "", routesConf("films"), "", nil)
		require.NoError(t, err)
		for _, p := range item.Pages {
			require.Contains(t, get(r, p.Href).Body.String(), "<h1>"+item.Label+`</h1><nav class="subnav"`, p.Href)
		}
	}
}

func TestNotFound(t *testing.T) {
	const plain = "404 page not found"
	r, err := NewHandler(nil, dtorrent.NewStats(), nil, nil, nil, nil, "", authedConf(), "", nil)
	require.NoError(t, err)
	sid, err := newSessionStoreForTest(t, r)
	require.NoError(t, err)

	ask := func(method, path string, signedIn bool, header ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8")
		for i := 0; i < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		if signedIn {
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid})
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusNotFound, w.Code, path)
		return w
	}

	body := ask(http.MethodGet, "/nope", true).Body.String()
	require.Contains(t, body, "<h1>Page not found</h1>")
	require.Contains(t, body, `<nav class="tabs"`)
	require.NotContains(t, body, "aria-current", "it's no place in the menu")

	require.Equal(t, plain, ask(http.MethodGet, "/nope", false).Body.String(), "signed out")
	require.Equal(t, plain, ask(http.MethodGet, "/nope", true, "Accept", "*/*").Body.String(), "not a browser")
	require.Equal(t, plain, ask(http.MethodGet, "/nope", true, "HX-Request", "true").Body.String(), "part of a page")
	require.Equal(t, plain, ask(http.MethodPost, "/nope", true).Body.String())
	for _, p := range []string{"/api/nope", "/api/v2/nope", "/debug/nope"} {
		require.Equal(t, plain, ask(http.MethodGet, p, true).Body.String(), p)
	}
}

// Nobody has to look at a page for shared folders who shares none.
func TestSharedIsThereOnceAFolderIs(t *testing.T) {
	srv := dtorrent.NewServer(nil, nil, &config.Server{Name: "holiday", Path: "/srv/holiday"})
	for _, tc := range []struct {
		servers []*dtorrent.Server
		page    string
		want    bool
	}{{nil, "/routes", false}, {nil, "/servers", true}, {[]*dtorrent.Server{srv}, "/routes", true}} {
		r, err := NewHandler(nil, dtorrent.NewStats(), nil, nil, tc.servers, nil, "", routesConf("films"), "", nil)
		require.NoError(t, err)
		require.Equal(t, tc.want, strings.Contains(get(r, tc.page).Body.String(), `href="/servers"`), "%d folders, %s", len(tc.servers), tc.page)
	}
}
