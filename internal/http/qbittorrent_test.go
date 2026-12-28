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
	"strings"
	"testing"
	"time"

	atorrent "github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/Apollogeddon/distribyted/internal/config"
	"github.com/Apollogeddon/distribyted/internal/torrent"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	keeps map[string]torrent.Kept
}

func (f *fakeFiles) Keeps() map[string]torrent.Kept { return f.keeps }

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

// Radarr and Sonarr refuse a magnet without trackers when dht is false or missing.
func TestQBitPreferences_DHT(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		conf := openConf()
		conf.Torrent = &config.TorrentGlobal{DisableDHT: disabled}
		h := testHandler(t, torrent.NewStats(), &mockTorrentService{}, nil, conf)
		var prefs map[string]any
		require.NoError(t, json.Unmarshal(send(h, "GET", "/api/v2/app/preferences", "", "").Body.Bytes(), &prefs))
		require.Equal(t, !disabled, prefs["dht"])
	}
}

// listFixture has three torrents with their files and one without: hashes aa.. to dd.., of which
// cc.. is in two routes and dd.. waits for its metadata.
func listFixture(t *testing.T) (http.Handler, *torrent.Stats) {
	t.Helper()
	ss := torrent.NewStats()
	add := func(b byte, name string, size int64, routes ...string) {
		m := mockTorrent{hash: metainfo.Hash(bytes.Repeat([]byte{b}, 20)), name: name}
		for _, r := range routes {
			if size == 0 {
				ss.Add(r, &m)
			} else {
				ss.Add(r, &infoTorrent{mockTorrent: m, info: &metainfo.Info{Name: name, Length: size}})
			}
		}
	}
	add(0xaa, "Zebra", 30, "films")
	add(0xbb, "Mango", 10, "shows")
	add(0xcc, "Apple", 20, "films", "shows")
	add(0xdd, "Kiwi", 0, "")
	return testHandler(t, ss, &mockTorrentService{}, nil, openConf()), ss
}

func TestQBitTorrentsInfo_Parameters(t *testing.T) {
	h, _ := listFixture(t)
	a, b, c := strings.Repeat("aa", 20), strings.Repeat("bb", 20), strings.Repeat("cc", 20)
	const everything = "Zebra Mango Apple Kiwi"
	for query, want := range map[string]string{
		"": everything,

		"hashes=" + a: "Zebra",
		"hashes=" + strings.ToUpper(b) + "%7C%7C" + c: "Mango Apple",
		"hashes=%7C":                        everything,
		"hashes=" + strings.Repeat("0", 40): "",
		"hashes=" + a + "&category=shows":   "",

		"filter=all":         everything,
		"filter=nonsense":    everything,
		"filter=active":      everything,
		"filter=resumed":     everything,
		"filter=running":     everything,
		"filter=downloading": "Kiwi",
		"filter=seeding":     "Zebra Mango Apple",
		"filter=completed":   "Zebra Mango Apple",
		"filter=paused":      "",
		"filter=stopped":     "",
		"filter=inactive":    "",
		"filter=stalled":     "",
		"filter=errored":     "",

		"category=films":   "Zebra Apple",
		"category=":        "Kiwi",
		"category=missing": "",
		"category=all":     "",

		"sort=name":                    "Apple Kiwi Mango Zebra",
		"sort=name&reverse=true":       "Zebra Mango Kiwi Apple",
		"sort=name&reverse=True":       "Zebra Mango Kiwi Apple",
		"sort=name&reverse=1":          "Apple Kiwi Mango Zebra",
		"sort=size":                    "Kiwi Mango Apple Zebra",
		"sort=progress":                "Kiwi Zebra Mango Apple",
		"sort=seq_dl":                  everything,
		"category=missing&sort=absent": "",

		"limit=2":                    "Zebra Mango",
		"limit=0":                    everything,
		"limit=-1":                   everything,
		"limit=x":                    everything,
		"limit=9":                    everything,
		"offset=1":                   "Mango Apple Kiwi",
		"offset=1&limit=2":           "Mango Apple",
		"offset=4":                   "",
		"offset=9&limit=2":           "",
		"offset=-1":                  "Kiwi",
		"offset=-3&limit=2":          "Mango Apple",
		"offset=-9":                  everything,
		"offset=-5&limit=2":          "Zebra",
		"offset=-9&limit=2":          "",
		"sort=name&limit=1&offset=1": "Kiwi",
	} {
		form, err := url.ParseQuery(query)
		require.NoError(t, err)
		for how, w := range map[string]*httptest.ResponseRecorder{
			"query": send(h, "GET", "/api/v2/torrents/info?"+query, "", ""),
			"form":  sendForm(h, "/api/v2/torrents/info", form),
		} {
			require.Equal(t, http.StatusOK, w.Code, "%s %s", how, query)
			var list []qBitTorrent
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
			require.NotNil(t, list, "an empty list, not null")
			var names []string
			for _, l := range list {
				names = append(names, l.Name)
			}
			assert.Equal(t, want, strings.Join(names, " "), "%s %s", how, query)
		}
	}
	require.Equal(t, http.StatusBadRequest, send(h, "GET", "/api/v2/torrents/info?sort=absent", "", "").Code)
}

func TestQBitTorrentsInfo_Times(t *testing.T) {
	h, ss := listFixture(t)
	a, d := strings.Repeat("aa", 20), strings.Repeat("dd", 20)
	added := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	ss.SetAdded(a, added)
	ss.SetAdded(d, added)
	list := func(path string) map[string]qBitTorrent {
		var l []qBitTorrent
		require.NoError(t, json.Unmarshal(send(h, "GET", path, "", "").Body.Bytes(), &l))
		out := make(map[string]qBitTorrent)
		for _, qbt := range l {
			out[qbt.Hash] = qbt
		}
		return out
	}
	first := list("/api/v2/torrents/info")
	require.Equal(t, added.Unix(), first[a].AddedOn)
	require.Equal(t, added.Unix(), first[a].CompletionOn)
	require.Equal(t, int64(-1), first[d].CompletionOn, "without its files it isn't complete")
	// not idle since 2020: it only started just now
	require.InDelta(t, time.Now().Unix(), first[a].LastActivity, 60)
	require.InDelta(t, time.Now().Unix(), first[strings.Repeat("bb", 20)].AddedOn, 60, "when it loaded, for want of better")

	time.Sleep(1100 * time.Millisecond) // the times are in seconds
	require.Equal(t, first, list("/api/v2/torrents/info"))
	var main struct{ Torrents map[string]qBitTorrent }
	require.NoError(t, json.Unmarshal(send(h, "GET", "/api/v2/sync/maindata", "", "").Body.Bytes(), &main))
	require.Equal(t, first, main.Torrents)
}

type piecesTorrent struct{ infoTorrent }

func (*piecesTorrent) PieceStateRuns() atorrent.PieceStateRuns {
	return atorrent.PieceStateRuns{
		{Length: 3, PieceState: atorrent.PieceState{Completion: storage.Completion{Complete: true, Ok: true}}},
		{Length: 5, PieceState: atorrent.PieceState{Completion: storage.Completion{Ok: true}}},
	}
}

func TestQBitTorrentsProperties(t *testing.T) {
	ss := torrent.NewStats()
	var st atorrent.TorrentStats
	st.BytesReadData.Add(100)
	st.BytesReadUsefulData.Add(90)
	st.BytesWrittenData.Add(50)
	st.TotalPeers, st.ActivePeers, st.ConnectedSeeders = 5, 4, 2
	known, waiting := metainfo.Hash{0xab}, metainfo.Hash{0xcd}
	ss.Add("shows", &piecesTorrent{infoTorrent{
		mockTorrent: mockTorrent{hash: known, name: "Mango", stats: st},
		info:        &metainfo.Info{Name: "Mango", Length: 8 << 14, PieceLength: 1 << 14},
	}})
	ss.Add("shows", &mockTorrent{hash: waiting, name: "Kiwi"})
	added := time.Now().Add(-time.Hour)
	ss.SetAdded(known.HexString(), added)
	conf := openConf()
	conf.Torrent = &config.TorrentGlobal{MaxConnsPerTorrent: 25}
	h := testHandler(t, ss, &mockTorrentService{}, nil, conf)

	w := send(h, "GET", "/api/v2/torrents/properties?hash="+strings.ToUpper(known.HexString()), "", "")
	require.Equal(t, http.StatusOK, w.Code)
	var p qBitProperties
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &p))
	require.InDelta(t, 3600, p.SeedingTime, 60)
	require.InDelta(t, 3600, p.TimeElapsed, 60)
	p.SeedingTime, p.TimeElapsed, p.DlSpeed, p.UpSpeed = 0, 0, 0, 0
	require.Equal(t, qBitProperties{
		Hash: known.HexString(), InfohashV1: known.HexString(), Name: "Mango", SavePath: "/mount/shows",
		NbConnections: 4, NbConnectionsLimit: 25,
		TotalDownloaded: 8 << 14, TotalDownloadedSession: 100, TotalUploadedSession: 50, TotalWasted: 10,
		DlSpeedAvg: -1, UpSpeedAvg: -1, DlLimit: -1, UpLimit: -1,
		Seeds: 2, SeedsTotal: 2, Peers: 3, PeersTotal: 3, ShareRatio: 1,
		TotalSize: 8 << 14, PiecesNum: 8, PieceSize: 1 << 14, PiecesHave: 3,
		AdditionDate: added.Unix(), CompletionDate: added.Unix(), CreationDate: -1, LastSeen: -1,
		HasMetadata: true, Progress: 1,
	}, p)

	w = sendForm(h, "/api/v2/torrents/properties", url.Values{"hash": {waiting.HexString()}})
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &p))
	require.False(t, p.HasMetadata)
	require.Zero(t, p.SeedingTime)
	require.Zero(t, p.Progress)
	require.Equal(t, int64(-1), p.CompletionDate)

	require.Equal(t, http.StatusNotFound, send(h, "GET", "/api/v2/torrents/properties?hash="+strings.Repeat("0", 40), "", "").Code)
	require.Equal(t, http.StatusBadRequest, send(h, "GET", "/api/v2/torrents/properties", "", "").Code)
}

// qBittorrent takes the uploaded files whatever their field is called, and clients rely on it.
func TestQBitTorrentsAdd_AnyFieldName(t *testing.T) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, field := range []string{"torrent__1", "torrents", "file", "torrent__0"} {
		info, err := bencode.Marshal(metainfo.Info{Name: field, PieceLength: 16384, Length: 1, Pieces: make([]byte, 20)})
		require.NoError(t, err)
		part, err := mw.CreateFormFile(field, field)
		require.NoError(t, err)
		require.NoError(t, (&metainfo.MetaInfo{InfoBytes: info}).Write(part))
	}
	require.NoError(t, mw.Close())

	added := make(chan string, 4)
	s := &mockTorrentService{addTorrentMetaInfoFunc: func(_ string, mi *metainfo.MetaInfo) error {
		info, err := mi.UnmarshalInfo()
		added <- info.Name
		return errors.Join(err, fmt.Errorf("refused %s", info.Name))
	}}
	h := testHandler(t, torrent.NewStats(), s, nil, openConf())
	for range 5 {
		w := send(h, "POST", "/api/v2/torrents/add", mw.FormDataContentType(), body.String())
		require.Equal(t, http.StatusInternalServerError, w.Code)
		require.Equal(t, "refused file", w.Body.String(), "the first by name, every time")
		require.ElementsMatch(t, []string{"file", "torrent__0", "torrent__1", "torrents"}, []string{<-added, <-added, <-added, <-added})
	}
}
