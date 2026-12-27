package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	"github.com/Apollogeddon/distribyted/internal/config"
	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	dtorrent "github.com/Apollogeddon/distribyted/internal/torrent"
)

var errBroken = errors.New("the store is broken")

func openConf() *config.Root {
	return &config.Root{HTTPGlobal: &config.HTTPGlobal{IP: "127.0.0.1", DisableAuth: true}}
}

func testHandler(t *testing.T, ss *dtorrent.Stats, s torrentService, cfs containerFS, conf *config.Root, opts ...HandlerOption) http.Handler {
	t.Helper()
	r, err := NewHandler(nil, ss, s, nil, nil, nil, "", conf, "/mount", cfs, opts...)
	require.NoError(t, err)
	return r
}

func send(h http.Handler, method, target, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func sendForm(h http.Handler, target string, v url.Values) *httptest.ResponseRecorder {
	return send(h, http.MethodPost, target, "application/x-www-form-urlencoded", v.Encode())
}

// Every way the file operations can be refused, and what the API and its caller are told.
func TestFileOperations_Refusals(t *testing.T) {
	links := func() (map[string]string, error) { return map[string]string{"films/a": "/r/a"}, nil }
	for _, c := range []struct {
		name, method, target, body string
		owned                      bool
		err                        error
		status                     int
	}{
		{"delete root", "DELETE", "/api/fs/", "", true, nil, 400},
		{"delete above root", "DELETE", "/api/fs/x/%2e%2e/%2e%2e", "", true, nil, 400},
		{"delete torrent content", "DELETE", "/api/fs/films/a", "", false, nil, 403},
		{"delete missing", "DELETE", "/api/fs/films/a", "", true, os.ErrNotExist, 404},
		{"delete not permitted", "DELETE", "/api/fs/films/a", "", true, os.ErrPermission, 403},
		{"delete a full folder", "DELETE", "/api/fs/films/a", "", true, dfs.ErrNotEmpty, 409},
		{"delete fails", "DELETE", "/api/fs/films/a", "", true, errBroken, 500},
		{"mkdir bad json", "POST", "/api/fs/mkdir", "{", true, nil, 400},
		{"mkdir root", "POST", "/api/fs/mkdir", `{"path":"/"}`, true, nil, 400},
		{"mkdir exists", "POST", "/api/fs/mkdir", `{"path":"/a"}`, true, os.ErrExist, 409},
		{"mkdir fails", "POST", "/api/fs/mkdir", `{"path":"/a"}`, true, errBroken, 500},
		{"rename bad json", "POST", "/api/fs/rename", "{", true, nil, 400},
		{"rename root", "POST", "/api/fs/rename", `{"old_path":"/","new_path":"/b"}`, true, nil, 400},
		{"rename to root", "POST", "/api/fs/rename", `{"old_path":"/a","new_path":"/a/.."}`, true, nil, 400},
		{"rename torrent content", "POST", "/api/fs/rename", `{"old_path":"/a","new_path":"/b"}`, false, nil, 403},
		{"rename missing", "POST", "/api/fs/rename", `{"old_path":"/a","new_path":"/b"}`, true, os.ErrNotExist, 404},
		{"rename onto another", "POST", "/api/fs/rename", `{"old_path":"/a","new_path":"/b"}`, true, os.ErrExist, 409},
		{"rename not permitted", "POST", "/api/fs/rename", `{"old_path":"/a","new_path":"/b"}`, true, os.ErrPermission, 403},
		{"rename a full folder", "POST", "/api/fs/rename", `{"old_path":"/a","new_path":"/b"}`, true, dfs.ErrNotEmpty, 409},
		{"link fails", "POST", "/api/links", `{"old_path":"/a","new_path":"/b"}`, true, errBroken, 500},
		{"unlink a full folder", "DELETE", "/api/links/films/a", "", true, dfs.ErrNotEmpty, 409},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := 0
			fail := func() error { calls++; return c.err }
			cfs := &mockLinkFs{
				isOwnedFunc: func(string) bool { return c.owned },
				removeFunc:  func(string) error { return fail() },
				mkdirFunc:   func(string) error { return fail() },
				renameFunc:  func(string, string) error { return fail() },
				linkFunc:    func(string, string) error { return fail() },
			}
			h := testHandler(t, dtorrent.NewStats(), &mockTorrentService{listLinksFunc: links}, cfs, openConf())
			w := send(h, c.method, c.target, "application/json", c.body)
			require.Equal(t, c.status, w.Code, w.Body)
			var resp struct{ Error string }
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.NotEmpty(t, resp.Error)
			if c.err == nil {
				require.Zero(t, calls, "refused before anything is touched")
			} else {
				require.Equal(t, 1, calls)
			}
		})
	}
}

// A store that can't be read isn't one without the link: nothing is removed.
func TestRemoveLink_ListingFails(t *testing.T) {
	cfs := &mockLinkFs{removeFunc: func(string) error { t.Error("removed"); return nil }}
	s := &mockTorrentService{listLinksFunc: func() (map[string]string, error) { return nil, errBroken }}
	h := testHandler(t, dtorrent.NewStats(), s, cfs, openConf())
	require.Equal(t, http.StatusInternalServerError, send(h, "DELETE", "/api/links/films/a", "", "").Code)
	w := send(h, "GET", "/links/list", "", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "store is broken")
}

func TestLinksPage_DeleteAndForms(t *testing.T) {
	var removed []string
	s := &mockTorrentService{listLinksFunc: func() (map[string]string, error) {
		return map[string]string{"films/a.mkv": "/r/a.mkv"}, nil
	}}
	cfs := &mockLinkFs{
		removeFunc: func(p string) error { removed = append(removed, p); return nil },
		linkFunc:   func(string, string) error { return nil },
	}
	h := testHandler(t, dtorrent.NewStats(), s, cfs, openConf())

	w := send(h, "DELETE", "/links/entry?path=/films/other.mkv", "", "")
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Empty(t, removed)
	w = send(h, "DELETE", "/links/entry?path=/films/a.mkv", "", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, []string{"/films/a.mkv"}, removed)
	require.Contains(t, w.Header().Get("HX-Trigger"), "links-changed")

	w = send(h, "GET", "/links/form?source=/r/a.mkv", "", "")
	require.Contains(t, w.Body.String(), `value="/a.mkv"`)
	w = sendForm(h, "/links", url.Values{"source": {"/r/a.mkv"}, "target": {"/films/.."}})
	require.Equal(t, http.StatusUnprocessableEntity, w.Code)
	w = sendForm(h, "/links", url.Values{"source": {"/r/a.mkv"}, "target": {"/b.mkv"}, "in_dialog": {"true"}})
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Header().Get("HX-Trigger"), "file-dialog")
}

func TestAPILog_NoFile(t *testing.T) {
	r, err := NewHandler(nil, dtorrent.NewStats(), nil, nil, nil, nil, filepath.Join(t.TempDir(), "none.log"), openConf(), "", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusInternalServerError, send(r, "GET", "/api/log", "", "").Code)
	require.Contains(t, send(r, "GET", "/logs/list", "", "").Body.String(), "read the log file")
}

func qbitFixture() (ss *dtorrent.Stats, known, unknown string) {
	ss = dtorrent.NewStats()
	var st torrent.TorrentStats
	st.BytesReadData.Add(1024)
	st.BytesWrittenData.Add(512)
	st.TotalPeers, st.ConnectedSeeders = 5, 2
	a, b := metainfo.Hash{0xaa}, metainfo.Hash{0xbb}
	ss.Add("films", &infoTorrent{
		mockTorrent: mockTorrent{hash: a, name: "Film.2024", stats: st},
		info:        &metainfo.Info{Name: "Film.2024", Length: 4096},
	})
	ss.Add("shows", &mockTorrent{hash: b, name: "Show.S01"})
	return ss, a.HexString(), b.HexString()
}

// The sync and info calls describe a torrent alike: one whose files are known is complete, so
// the app that asked for it imports it, and one still waiting for its metadata isn't.
func TestQBit_TorrentsAsRadarrSeesThem(t *testing.T) {
	ss, known, unknown := qbitFixture()
	conf := openConf()
	conf.Routes = []*config.Route{{Name: "books"}}
	h := testHandler(t, ss, &mockTorrentService{}, nil, conf)
	sendForm(h, "/api/v2/torrents/createCategory", url.Values{"category": {"made"}})

	var main struct {
		FullUpdate  bool                   `json:"full_update"`
		Torrents    map[string]qBitTorrent `json:"torrents"`
		Categories  map[string]struct{ Name, SavePath string }
		ServerState struct {
			Status string `json:"connection_status"`
			Down   int64  `json:"dl_info_data"`
			Up     int64  `json:"up_info_data"`
		} `json:"server_state"`
	}
	w := send(h, "GET", "/api/v2/sync/maindata", "", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &main))
	require.True(t, main.FullUpdate)
	require.Equal(t, "connected", main.ServerState.Status)
	require.Equal(t, int64(1024), main.ServerState.Down)
	require.Equal(t, int64(512), main.ServerState.Up)

	var cats map[string]struct{ Name, SavePath string }
	require.NoError(t, json.Unmarshal(send(h, "GET", "/api/v2/torrents/categories", "", "").Body.Bytes(), &cats))
	require.Equal(t, cats, main.Categories)
	require.Len(t, cats, 4, "configured, made, and in use")
	for name, c := range cats {
		require.Equal(t, name, c.Name)
		require.Equal(t, "/mount/"+name, c.SavePath)
	}

	var list []qBitTorrent
	require.NoError(t, json.Unmarshal(send(h, "GET", "/api/v2/torrents/info", "", "").Body.Bytes(), &list))
	require.Len(t, list, 2)
	require.Len(t, main.Torrents, 2)
	for _, l := range list {
		m := main.Torrents[l.Hash]
		require.Equal(t, []any{l.State, l.Progress, l.Size, l.Category, l.SavePath, l.ContentPath, l.NumSeeds, l.NumLeechs},
			[]any{m.State, m.Progress, m.Size, m.Category, m.SavePath, m.ContentPath, m.NumSeeds, m.NumLeechs})
	}
	f, s := main.Torrents[known], main.Torrents[unknown]
	require.Equal(t, "uploading", f.State)
	require.Equal(t, 1.0, f.Progress)
	require.Equal(t, int64(4096), f.Size)
	require.Equal(t, "/mount/films/Film.2024", f.ContentPath)
	require.Equal(t, []int{2, 3}, []int{f.NumSeeds, f.NumLeechs})
	require.Equal(t, "stalledDL", s.State)
	require.Zero(t, s.Progress)

	require.NoError(t, json.Unmarshal(send(h, "GET", "/api/v2/torrents/info?category=shows", "", "").Body.Bytes(), &list))
	require.Len(t, list, 1)
	require.Equal(t, unknown, list[0].Hash)
	require.Equal(t, "0", send(h, "GET", "/api/v2/transfer/speedLimitsMode", "", "").Body.String())
}

func TestQBit_RemoveCategories(t *testing.T) {
	h := testHandler(t, dtorrent.NewStats(), &mockTorrentService{}, nil, openConf())
	for _, c := range []string{"a", "b", "c", "kept"} {
		sendForm(h, "/api/v2/torrents/createCategory", url.Values{"category": {c}})
	}
	sendForm(h, "/api/v2/torrents/removeCategories", url.Values{"categories": {"a\n b |c|missing"}})
	sendForm(h, "/api/v2/torrents/removeCategories", url.Values{"categories": {"|"}})
	var cats map[string]any
	require.NoError(t, json.Unmarshal(send(h, "GET", "/api/v2/torrents/categories", "", "").Body.Bytes(), &cats))
	require.Len(t, cats, 1)
	require.Contains(t, cats, "kept")
}

// Only the hashes named are deleted: a stray separator, or no hash at all, deletes nothing more.
func TestQBit_DeleteOnlyWhatIsNamed(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for in, want := range map[string][]string{
		"":                                   nil,
		"||":                                 nil,
		" " + strings.ToUpper(a) + " ||" + b: {a, b},
	} {
		var got []string
		h := testHandler(t, dtorrent.NewStats(), &mockTorrentService{
			removeFromHashOnlyFunc: func(h string) error { got = append(got, h); return nil },
		}, nil, openConf())
		require.Equal(t, http.StatusOK, sendForm(h, "/api/v2/torrents/delete", url.Values{"hashes": {in}}).Code)
		require.Equal(t, want, got, in)
	}
}

func addForm(t testing.TB, file []byte, fields map[string]string) (contentType, body string) {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	fw, err := w.CreateFormFile("torrents", "a.torrent")
	require.NoError(t, err)
	_, err = fw.Write(file)
	require.NoError(t, err)
	for k, v := range fields {
		require.NoError(t, w.WriteField(k, v))
	}
	require.NoError(t, w.Close())
	return w.FormDataContentType(), b.String()
}

func TestQBit_AddUnreadableTorrentFile(t *testing.T) {
	s := &mockTorrentService{addTorrentMetaInfoFunc: func(string, *metainfo.MetaInfo) error {
		t.Error("added")
		return nil
	}}
	ct, body := addForm(t, []byte("<html>rate limited</html>"), map[string]string{"category": "films"})
	w := send(testHandler(t, dtorrent.NewStats(), s, nil, openConf()), "POST", "/api/v2/torrents/add", ct, body)
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Contains(t, w.Body.String(), "a.torrent")
}

// Whatever a client sends, no form crashes a handler, and a deletion is only ever asked for
// by a hash that was in it.
func FuzzQBitForms(f *testing.F) {
	f.Add("a|b", "0|1", "0", "films", "magnet:?xt=urn:btih:"+strings.Repeat("a", 40), []byte("d4:infod4:name1:aee"))
	f.Add("all", "", "-1", "", "\n\n", []byte("d"))
	f.Add("||", "9999999999999999999", "7", "../..", "http://x", []byte("d4:infoi-1ee"))
	f.Add(" A |\x00", "1|", "x", "a|b\nc", "", []byte(nil))
	f.Fuzz(func(t *testing.T, hashes, ids, prio, category, urls string, file []byte) {
		s := &mockTorrentService{
			fakeFiles:              fakeFiles{err: dtorrent.ErrNoMetadata},
			addMagnetFunc:          func(string, string) error { return nil },
			addTorrentMetaInfoFunc: func(string, *metainfo.MetaInfo) error { return nil },
			removeFromHashOnlyFunc: func(h string) error {
				if h == "" || !strings.Contains(strings.ToLower(hashes), h) {
					t.Errorf("deleted %q for %q", h, hashes)
				}
				return nil
			},
		}
		h := testHandler(t, dtorrent.NewStats(), s, nil, openConf())
		ct, body := addForm(t, file, map[string]string{"urls": urls, "category": category})
		ws := []*httptest.ResponseRecorder{
			sendForm(h, "/api/v2/torrents/delete", url.Values{"hashes": {hashes}}),
			sendForm(h, "/api/v2/torrents/filePrio", url.Values{"hash": {hashes}, "id": {ids}, "priority": {prio}}),
			sendForm(h, "/api/v2/torrents/createCategory", url.Values{"category": {category}}),
			sendForm(h, "/api/v2/torrents/removeCategories", url.Values{"categories": {category}}),
			send(h, "GET", "/api/v2/sync/maindata", "", ""),
		}
		for i, w := range ws {
			if w.Code >= 500 {
				t.Errorf("request %d: %d %s", i, w.Code, w.Body)
			}
		}
		// a file that isn't a torrent is a 500 with a message; a panic has none
		if w := send(h, "POST", "/api/v2/torrents/add", ct, body); w.Code >= 500 && w.Body.Len() == 0 {
			t.Errorf("add: %d", w.Code)
		}
	})
}

// No path reaches the root, or anything not named, whatever dots and slashes it's made of.
func FuzzEntryPaths(f *testing.F) {
	for _, p := range []string{"/", "", ".", "..", "/a/..", "//", "/films/a.mkv", "a/../../b", "/a/./b/", "\x00", "\\a"} {
		f.Add(p, "/b")
	}
	f.Fuzz(func(t *testing.T, p, q string) {
		clean := normalizeLinkPath(p)
		if !strings.HasPrefix(clean, "/") || normalizeLinkPath(clean) != clean {
			t.Errorf("%q normalised to %q", p, clean)
		}
		notRoot := func(got string) error {
			if normalizeLinkPath(got) == "/" && !strings.HasPrefix(got, "..") {
				t.Errorf("%q reached the root as %q", p, got)
			}
			return nil
		}
		cfs := &mockLinkFs{
			isOwnedFunc: func(string) bool { return true },
			removeFunc:  notRoot, mkdirFunc: notRoot,
			renameFunc: func(a, b string) error { return errors.Join(notRoot(a), notRoot(b)) },
		}
		s := &mockTorrentService{listLinksFunc: func() (map[string]string, error) {
			return map[string]string{strings.TrimPrefix(p, "/"): "/x"}, nil
		}}
		_ = removeEntry(cfs, p)
		_ = makeDir(cfs, p)
		_ = renameEntry(cfs, p, q)
		_ = removeLink(cfs, s, p)
	})
}

func TestNew_PortTaken(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	_, port, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	conf := openConf()
	conf.HTTPGlobal.Port, err = strconv.Atoi(port)
	require.NoError(t, err)
	err = New(nil, dtorrent.NewStats(), nil, nil, nil, nil, "", conf, "", nil)
	require.ErrorContains(t, err, "error initializing server")
}

// Profiles are off unless asked for, and then need the same login as the pages.
func TestPprof(t *testing.T) {
	conf := openConf()
	require.Equal(t, http.StatusNotFound, send(testHandler(t, dtorrent.NewStats(), nil, nil, conf), "GET", "/debug/pprof/heap", "", "").Code)
	conf.HTTPGlobal.Pprof = true
	require.Equal(t, http.StatusOK, send(testHandler(t, dtorrent.NewStats(), nil, nil, conf), "GET", "/debug/pprof/heap", "", "").Code)
	conf.HTTPGlobal.DisableAuth, conf.HTTPGlobal.User, conf.HTTPGlobal.Pass = false, "u", "p"
	require.NotEqual(t, http.StatusOK, send(testHandler(t, dtorrent.NewStats(), nil, nil, conf), "GET", "/debug/pprof/heap", "", "").Code)
}

// A mount that isn't there is said on the dashboard, once it has had time to come up.
func TestDashboard_MountDown(t *testing.T) {
	var o handlerOptions
	up := false
	WithMount(func() bool { return up })(&o)
	WithLoading(func() dtorrent.LoadProgress { return dtorrent.LoadProgress{} })(&o)
	ss, _, _ := qbitFixture()
	start := time.Now()
	d := &dashboard{conf: openConf(), ss: ss, fusePath: "/mount", opts: o, started: start}
	says := func(at time.Time) bool {
		return strings.Contains(fmt.Sprintf("%+v", d.stats(at, false)), "The mount at /mount isn't there")
	}
	require.False(t, says(start))
	require.True(t, says(start.Add(mountGrace)))
	up = true
	require.False(t, says(start.Add(mountGrace)))
}

func TestServersPage_NotStarted(t *testing.T) {
	srv := dtorrent.NewServer(nil, nil, &config.Server{Name: "holiday", Path: "/srv/holiday"})
	r, err := NewHandler(nil, dtorrent.NewStats(), nil, nil, []*dtorrent.Server{srv}, nil, "", openConf(), "", nil)
	require.NoError(t, err)
	for _, p := range []string{"/servers", "/servers/list"} {
		w := send(r, "GET", p, "", "")
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), "Not updated yet")
	}
	require.Equal(t, "warn", newServersPage([]*dtorrent.Server{srv}).Servers[0].Level)
}

func TestFilePrepare_Refusals(t *testing.T) {
	cfs := &mockLinkFs{readDirFunc: func(p string) (map[string]dfs.File, error) {
		if p != "/films" {
			return nil, os.ErrNotExist
		}
		return map[string]dfs.File{"plain.txt": dfs.NewMemoryFile([]byte("x"))}, nil
	}}
	h := testHandler(t, dtorrent.NewStats(), nil, cfs, openConf())
	for _, p := range []string{"/films/plain.txt", "/films/none.mkv", "/gone/a.mkv"} {
		require.Equal(t, http.StatusNotFound, sendForm(h, "/files/prepare", url.Values{"path": {p}, "what": {"all"}}).Code, p)
	}
	require.Equal(t, int64(-1), wholeFileLimit(&config.Root{Torrent: &config.TorrentGlobal{GlobalCacheSize: -1}}))
}
