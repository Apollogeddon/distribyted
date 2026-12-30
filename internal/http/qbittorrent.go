package http

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"mime/multipart"
	"net/http"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Apollogeddon/distribyted/internal/config"
	"github.com/Apollogeddon/distribyted/internal/fs"
	"github.com/Apollogeddon/distribyted/internal/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
)

// qBitTorrent represents a torrent in qBittorrent API format
type qBitTorrent struct {
	Hash           string  `json:"hash"`
	Name           string  `json:"name"`
	Size           int64   `json:"size"`
	Progress       float64 `json:"progress"`
	Dlspeed        int64   `json:"dlspeed"`
	Upspeed        int64   `json:"upspeed"`
	Priority       int     `json:"priority"`
	NumSeeds       int     `json:"num_seeds"`
	NumLeechs      int     `json:"num_leechs"`
	State          string  `json:"state"`
	SavePath       string  `json:"save_path"`
	ContentPath    string  `json:"content_path"`
	Category       string  `json:"category"`
	AddedOn        int64   `json:"added_on"`
	CompletionOn   int64   `json:"completion_on"`
	Tracker        string  `json:"tracker"`
	Tags           string  `json:"tags"`
	AmountLeft     int64   `json:"amount_left"`
	Completed      int64   `json:"completed"`
	TotalSize      int64   `json:"total_size"`
	Ratio          float64 `json:"ratio"`
	Eta            int64   `json:"eta"`
	Uploaded       int64   `json:"uploaded"`
	Downloaded     int64   `json:"downloaded"`
	Availability   float64 `json:"availability"`
	SequentialDl   bool    `json:"seq_dl"`
	FirstLastPiece bool    `json:"f_l_piece_prio"`
	LastActivity   int64   `json:"last_activity"`
	// RatioLimit and SeedingTimeLimit are when to stop seeding, or -2 for the preferences' limits
	RatioLimit       float64 `json:"ratio_limit"`
	SeedingTimeLimit int64   `json:"seeding_time_limit"`
}

func qBitWebapiVersionHandler(c *gin.Context) {
	// Mocked webapi version for compatibility
	c.String(http.StatusOK, "2.8.19")
}

func qBitAppVersionHandler(c *gin.Context) {
	// Mocked app version for compatibility
	c.String(http.StatusOK, "v4.3.5")
}

func qBitAppPreferencesHandler(conf *config.Root, fusePath string) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Mocked preferences for compatibility
		pref := gin.H{
			"save_path":                 fusePath,
			"temp_path_enabled":         false,
			"listen_port":               8999,
			"upnp":                      false,
			"dl_limit":                  0,
			"up_limit":                  0,
			"max_connects":              500,
			"max_connects_per_torrent":  100,
			"max_uploads":               -1,
			"max_uploads_per_torrent":   -1,
			"web_ui_port":               4444,
			"scan_dirs":                 make(map[string]interface{}),
			"export_dir":                "",
			"mail_notification_enabled": false,
		}

		if conf.HTTPGlobal != nil {
			pref["web_ui_port"] = conf.HTTPGlobal.Port
		}

		if conf.Torrent != nil {
			// qbit uses enabled, distribyted uses disabled
			pref["ipv6_enabled"] = !conf.Torrent.DisableIPv6
			// Radarr and Sonarr refuse a magnet without trackers unless DHT is on
			pref["dht"] = !conf.Torrent.DisableDHT
		}

		c.JSON(http.StatusOK, pref)
	}
}

func qBitAppSetPreferencesHandler(c *gin.Context) {
	// Dummy set preferences, always success
	c.String(http.StatusOK, "Ok.")
}

func qBitTransferInfoHandler(ss *torrent.Stats) gin.HandlerFunc {
	return func(c *gin.Context) {
		torrents := ss.GetAllTorrents()
		var totalDownloadData int64
		var totalUploadData int64

		for _, t := range torrents {
			st := t.Stats()
			totalDownloadData += st.BytesReadData.Int64()
			totalUploadData += st.BytesWrittenData.Int64()
		}

		gs := ss.GlobalStats()
		var dlSpeed int64
		var upSpeed int64
		if gs.TimePassed > 0 {
			dlSpeed = int64(float64(gs.DownloadedBytes) / gs.TimePassed)
			upSpeed = int64(float64(gs.UploadedBytes) / gs.TimePassed)
		}

		c.JSON(http.StatusOK, gin.H{
			"connection_status":    "connected",
			"dht_nodes":            0,
			"dl_info_data":         totalDownloadData,
			"dl_info_speed":        dlSpeed,
			"dl_rate_limit":        0,
			"up_info_data":         totalUploadData,
			"up_info_speed":        upSpeed,
			"up_rate_limit":        0,
			"refresh_interval":     2000,
			"queueing_enabled":     false,
			"use_alt_speed_limits": false,
		})
	}
}

type categoryStore struct {
	mu   sync.RWMutex
	cats map[string]bool
}

func newCategoryStore() *categoryStore {
	return &categoryStore{cats: make(map[string]bool)}
}

// categoryPath is where a category's torrents are: in the mount, or where its route saves them.
func categoryPath(category, fusePath string, folders map[string]string) string {
	if f := folders[category]; f != "" {
		return f
	}
	if category == "" {
		return fusePath
	}
	return fusePath + "/" + category
}

// routes are the ones loaded at startup: re-reading the config file on every poll cost a
// parse per request, and regenerated the file with a new password if it had been removed
func qBitTorrentsCategoriesHandler(cs *categoryStore, routes []*config.Route, ss *torrent.Stats, fusePath string) gin.HandlerFunc {
	folders := config.SaveFolders(routes)
	return func(c *gin.Context) {
		resp := make(map[string]gin.H)

		// First, add all explicitly configured routes
		for _, r := range routes {
			savePath := categoryPath(r.Name, fusePath, folders)
			resp[r.Name] = gin.H{
				"name":     r.Name,
				"savePath": savePath,
			}
		}

		// Add dynamically created categories
		cs.mu.RLock()
		for cat := range cs.cats {
			savePath := categoryPath(cat, fusePath, folders)
			resp[cat] = gin.H{
				"name":     cat,
				"savePath": savePath,
			}
		}
		cs.mu.RUnlock()

		// Also add any routes that have active torrents
		for _, name := range ss.RouteNames() {
			if _, exists := resp[name]; !exists {
				savePath := categoryPath(name, fusePath, folders)
				resp[name] = gin.H{
					"name":     name,
					"savePath": savePath,
				}
			}
		}

		c.JSON(http.StatusOK, resp)
	}
}

func qBitTorrentsCreateCategoryHandler(cs *categoryStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		category := c.PostForm("category")
		if category != "" {
			cs.mu.Lock()
			cs.cats[category] = true
			cs.mu.Unlock()
		}
		c.String(http.StatusOK, "")
	}
}

func qBitTorrentsRemoveCategoriesHandler(cs *categoryStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		categories := c.PostForm("categories")
		catList := strings.FieldsFunc(categories, func(r rune) bool {
			return r == '\n' || r == '|'
		})
		if len(catList) == 0 && categories != "" {
			catList = []string{categories}
		}

		cs.mu.Lock()
		for _, cat := range catList {
			cat = strings.TrimSpace(cat)
			delete(cs.cats, cat)
		}
		cs.mu.Unlock()
		c.String(http.StatusOK, "")
	}
}

func qBitTorrentsMockHandler(c *gin.Context) {
	// A generic mock handler for endpoints like pause, resume, setCategory, addTags.
	c.String(http.StatusOK, "")
}

const (
	// qBitStateMetadata is a magnet whose files aren't known yet
	qBitStateMetadata = "metaDL"
	// qBitStateReady is every other torrent: complete, so that Radarr and Sonarr import it
	qBitStateReady = "uploading"
	// qBitStateMoving is one whose files are being written to where torrents/setLocation put it
	qBitStateMoving = "moving"
	// qBitStateError is one of those that stopped
	qBitStateError = "error"
	// a torrent of a route that saves to disk is a download like qBittorrent's own: waiting for
	// others, on its way, without anyone to get it from, and done
	qBitStateQueued      = "queuedDL"
	qBitStateDownloading = "downloading"
	qBitStateStalled     = "stalledDL"
	qBitStateSaved       = "pausedUP"

	// qBitNoEta is the time left when that can't be told
	qBitNoEta = 8640000
)

// keepLister is what knows of the torrents saved to disk. *torrent.Service satisfies it.
type keepLister interface {
	Keeps() map[string]torrent.Kept
}

// keepsOf is what s keeps, or nothing without a service.
func keepsOf(s keepLister) map[string]torrent.Kept {
	if s == nil {
		return nil
	}
	return s.Keeps()
}

// newQBitTorrent describes t to a qBittorrent client. Its files can be read as soon as they're
// known, so from then on it's complete, unless it's being saved to disk: then it's as complete
// as what's written.
func newQBitTorrent(t fs.Torrent, ts *torrent.TorrentStats, category, fusePath string, keeps map[string]torrent.Kept) qBitTorrent {
	name := t.Name()
	savePath := fusePath
	if category != "" {
		savePath = fusePath + "/" + category
	}

	// not known for one from the configuration file: the time it loaded at least stays the same
	added := ts.Added
	if added.IsZero() {
		added = ts.Loaded
	}
	// tools remove torrents that have been idle for long, so one that hasn't transferred
	// anything yet counts from when it loaded, not from when it was added
	active := ts.LastTransfer
	for _, at := range []time.Time{ts.Loaded, added} {
		if at.After(active) {
			active = at
		}
	}

	qbt := qBitTorrent{
		Hash:         ts.Hash,
		Name:         name,
		State:        qBitStateMetadata,
		SavePath:     savePath,
		ContentPath:  savePath + "/" + name,
		Category:     category,
		AddedOn:      added.Unix(),
		CompletionOn: -1,
		Ratio:        1.0,
		Availability: 1.0,
		LastActivity: active.Unix(),
		NumSeeds:     ts.Seeders,
		NumLeechs:    ts.Peers - ts.Seeders,

		RatioLimit: -2, SeedingTimeLimit: -2,
	}
	if ts.TimePassed > 0 {
		qbt.Dlspeed = int64(float64(ts.DownloadedBytes) / ts.TimePassed)
		qbt.Upspeed = int64(float64(ts.UploadedBytes) / ts.TimePassed)
	}
	k, kept := keeps[ts.Hash]
	saves := kept && slices.Contains(k.Routes, category)
	kept = saves || kept && k.ByHand // else it streams here, and only another route saves it
	saves = saves && k.From == ""
	if saves {
		qbt.SavePath, qbt.ContentPath = k.Location, filepath.Join(k.Location, name)
	}
	if info := t.Info(); info != nil {
		size := info.TotalLength()
		qbt.State = qBitStateReady
		qbt.Progress = 1.0
		qbt.CompletionOn = qbt.AddedOn
		qbt.Size, qbt.TotalSize, qbt.Completed, qbt.Downloaded = size, size, size, size
		if ts.Settling && !kept {
			qbt.settle()
		}
		if kept {
			qbt.keep(k)
		}
		if saves {
			qbt.download(k)
		}
	}
	return qbt
}

// settle describes a torrent whose files may still be chosen as one that has only started, as an app imports
// everything that's in the folder of a complete one, also what is left out of it a moment later.
func (q *qBitTorrent) settle() {
	q.State = qBitStateDownloading
	q.Progress, q.Completed, q.Downloaded = 0, 0, 0
	q.AmountLeft, q.CompletionOn, q.Eta = q.Size, -1, qBitNoEta
}

// keep describes a torrent saved to disk as qBittorrent does one it moves: in the old place
// until all of it is in the new one.
func (q *qBitTorrent) keep(k torrent.Kept) {
	at := k.From
	switch k.State {
	case torrent.KeepDone:
		at = k.Location
		q.CompletionOn = k.Finished.Unix()
	case torrent.KeepFailed:
		q.State = qBitStateError
	default:
		q.State = qBitStateMoving
	}
	if at != "" {
		q.SavePath, q.ContentPath = at, filepath.Join(at, q.Name)
	}
	if k.Size > 0 {
		q.Size = k.Size
	}
	q.Completed, q.Downloaded = q.Size, q.Size
	if k.State == torrent.KeepDone || k.From != "" {
		return
	}
	// an app that goes by these looks for the files once nothing is left, so until they're there, as
	// while one chosen later waits for its turn, something is
	q.AmountLeft = max(q.Size-k.Done, 1)
	q.Completed = max(q.Size-q.AmountLeft, 0)
	q.Downloaded = q.Completed
	q.CompletionOn = -1
	q.Progress = 0
	if q.Size > 0 {
		q.Progress = float64(q.Completed) / float64(q.Size)
	}
	q.Eta = qBitNoEta
	if q.Dlspeed > 0 && k.State == torrent.KeepSaving {
		q.Eta = min(q.AmountLeft/q.Dlspeed, qBitNoEta)
	}
}

// download gives a torrent of a route that saves to disk the state of a download. Once it's done, its
// limit for seeding is reached, so that Radarr and Sonarr remove it when they have imported it. They
// also move its files then, so one that something else has too stays short of the limit, which has
// them link or copy the files, and leave it.
func (q *qBitTorrent) download(k torrent.Kept) {
	switch {
	case k.State == torrent.KeepDone:
		q.State = qBitStateSaved
		if !k.Shared {
			q.RatioLimit = 0
		}
	case k.State == torrent.KeepFailed:
	case k.Waiting:
		q.State = qBitStateQueued
	case q.Dlspeed == 0 && q.NumSeeds+q.NumLeechs == 0:
		q.State = qBitStateStalled
	default:
		q.State = qBitStateDownloading
	}
}

// qBitParam is a parameter from the query or the form, and whether it was sent at all.
func qBitParam(c *gin.Context, key string) (string, bool) {
	v := c.Request.FormValue(key)
	_, sent := c.Request.Form[key]
	return v, sent
}

// qBitInt is a parameter's number, or 0 for one that isn't a number, as in qBittorrent.
func qBitInt(c *gin.Context, key string) int64 {
	v, _ := qBitParam(c, key)
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil {
		return 0
	}
	return n
}

// qBitFilterMatches reports whether a torrent in state passes a torrents/info filter, by both
// the names qBittorrent 4 has for them and those of 5. One it doesn't know passes everything.
func qBitFilterMatches(filter, state string) bool {
	switch filter {
	case "downloading":
		return state == qBitStateMetadata || state == qBitStateQueued || state == qBitStateDownloading || state == qBitStateStalled
	case "seeding":
		return state == qBitStateReady
	case "completed":
		return state == qBitStateReady || state == qBitStateSaved
	case "paused", "stopped":
		return state == qBitStateSaved
	case "stalled", "stalled_downloading":
		return state == qBitStateStalled
	case "moving":
		return state == qBitStateMoving
	case "errored":
		return state == qBitStateError
	case "inactive", "stalled_uploading", "checking":
		return false // no torrent here is ever in such a state
	default:
		return true // all, resumed, running and active among them
	}
}

// qBitSortFields are the fields of qBitTorrent that torrents/info can sort by, by JSON name.
var qBitSortFields = func() map[string]int {
	t := reflect.TypeFor[qBitTorrent]()
	fields := make(map[string]int, t.NumField())
	for i := range t.NumField() {
		fields[t.Field(i).Tag.Get("json")] = i
	}
	return fields
}()

func compareQBitField(a, b reflect.Value) int {
	switch {
	case a.Kind() == reflect.String:
		return cmp.Compare(a.String(), b.String())
	case a.CanInt():
		return cmp.Compare(a.Int(), b.Int())
	case a.CanFloat():
		return cmp.Compare(a.Float(), b.Float())
	default: // every flag is always off
		return 0
	}
}

// pageQBit is the part of list that offset and limit ask for. A negative offset counts from the
// end, and a limit that isn't positive is no limit.
func pageQBit(list []qBitTorrent, offset, limit int64) []qBitTorrent {
	size := int64(len(list))
	if offset < 0 {
		offset += size
	}
	end := size
	if limit > 0 {
		// an offset from before the start uses up some of the limit
		end = min(max(offset+limit, 0), size)
	}
	start := min(max(offset, 0), end)
	return list[start:end]
}

func qBitTorrentsInfoHandler(ss *torrent.Stats, s keepLister, who *askers, fusePath string) gin.HandlerFunc {
	return func(c *gin.Context) {
		who.asked(c)
		filter, _ := qBitParam(c, "filter")
		sortBy, _ := qBitParam(c, "sort")
		reverse, _ := qBitParam(c, "reverse")
		hashes, _ := qBitParam(c, "hashes")
		// no category is every torrent, and an empty one those without a category
		category, byCategory := qBitParam(c, "category")

		wanted := make(map[string]bool)
		for h := range strings.SplitSeq(hashes, "|") {
			if h != "" {
				wanted[strings.ToLower(h)] = true
			}
		}

		var torrents map[string]fs.Torrent
		if byCategory {
			torrents = ss.GetTorrentsInRoute(category)
		} else {
			torrents = ss.GetAllTorrents()
		}

		keeps := keepsOf(s)
		resp := make([]qBitTorrent, 0, len(torrents))
		for hash, t := range torrents {
			if len(wanted) > 0 && !wanted[hash] {
				continue
			}
			ts, err := ss.BriefOf(hash)
			if err != nil {
				// removed between listing and reading its stats
				continue
			}
			in := category
			if !byCategory {
				in = ss.GetRouteFromHash(hash)
			}
			if qbt := newQBitTorrent(t, ts, in, fusePath, keeps); qBitFilterMatches(filter, qbt.State) {
				resp = append(resp, qbt)
			}
		}

		// always in some order, so that pages don't overlap
		slices.SortFunc(resp, func(a, b qBitTorrent) int { return cmp.Compare(a.Hash, b.Hash) })
		if sortBy != "" && len(resp) > 0 {
			field, ok := qBitSortFields[sortBy]
			if !ok {
				c.String(http.StatusBadRequest, "'sort' parameter is invalid")
				return
			}
			slices.SortStableFunc(resp, func(a, b qBitTorrent) int {
				if strings.EqualFold(reverse, "true") {
					a, b = b, a
				}
				return compareQBitField(reflect.ValueOf(a).Field(field), reflect.ValueOf(b).Field(field))
			})
		}

		c.JSON(http.StatusOK, pageQBit(resp, qBitInt(c, "offset"), qBitInt(c, "limit")))
	}
}

// qBitProperties is a torrent's details in qBittorrent API format. What isn't known has the
// value qBittorrent gives it: -1, or nothing.
type qBitProperties struct {
	Hash                   string  `json:"hash"`
	InfohashV1             string  `json:"infohash_v1"`
	Name                   string  `json:"name"`
	SavePath               string  `json:"save_path"`
	TimeElapsed            int64   `json:"time_elapsed"`
	SeedingTime            int64   `json:"seeding_time"`
	Eta                    int64   `json:"eta"`
	NbConnections          int     `json:"nb_connections"`
	NbConnectionsLimit     int     `json:"nb_connections_limit"`
	TotalDownloaded        int64   `json:"total_downloaded"`
	TotalDownloadedSession int64   `json:"total_downloaded_session"`
	TotalUploaded          int64   `json:"total_uploaded"`
	TotalUploadedSession   int64   `json:"total_uploaded_session"`
	TotalWasted            int64   `json:"total_wasted"`
	DlSpeed                int64   `json:"dl_speed"`
	DlSpeedAvg             int64   `json:"dl_speed_avg"`
	UpSpeed                int64   `json:"up_speed"`
	UpSpeedAvg             int64   `json:"up_speed_avg"`
	DlLimit                int64   `json:"dl_limit"`
	UpLimit                int64   `json:"up_limit"`
	Seeds                  int     `json:"seeds"`
	SeedsTotal             int     `json:"seeds_total"`
	Peers                  int     `json:"peers"`
	PeersTotal             int     `json:"peers_total"`
	ShareRatio             float64 `json:"share_ratio"`
	Reannounce             int64   `json:"reannounce"`
	TotalSize              int64   `json:"total_size"`
	PiecesNum              int     `json:"pieces_num"`
	PieceSize              int64   `json:"piece_size"`
	PiecesHave             int     `json:"pieces_have"`
	CreatedBy              string  `json:"created_by"`
	Comment                string  `json:"comment"`
	AdditionDate           int64   `json:"addition_date"`
	CompletionDate         int64   `json:"completion_date"`
	CreationDate           int64   `json:"creation_date"`
	LastSeen               int64   `json:"last_seen"`
	HasMetadata            bool    `json:"has_metadata"`
	Progress               float64 `json:"progress"`
}

func qBitTorrentsPropertiesHandler(ss *torrent.Stats, s keepLister, conf *config.Root, fusePath string) gin.HandlerFunc {
	connLimit := -1
	if conf.Torrent != nil && conf.Torrent.MaxConnsPerTorrent > 0 {
		connLimit = conf.Torrent.MaxConnsPerTorrent
	}
	return func(c *gin.Context) {
		hash, _ := qBitParam(c, "hash")
		if hash == "" {
			c.String(http.StatusBadRequest, "Missing required parameters: hash")
			return
		}
		hash = strings.ToLower(hash)
		t, ok := ss.GetAllTorrents()[hash]
		ts, err := ss.Stats(hash)
		if !ok || err != nil {
			c.String(http.StatusNotFound, torrent.ErrTorrentNotFound.Error())
			return
		}
		qbt := newQBitTorrent(t, ts, ss.GetRouteFromHash(hash), fusePath, keepsOf(s))
		st := t.Stats()

		// the totals are those torrents/info gives, and the session's what peers really sent
		p := qBitProperties{
			Hash:                   qbt.Hash,
			InfohashV1:             qbt.Hash,
			Name:                   qbt.Name,
			SavePath:               qbt.SavePath,
			TimeElapsed:            max(time.Now().Unix()-qbt.AddedOn, 0),
			Eta:                    qbt.Eta,
			NbConnections:          st.ActivePeers,
			NbConnectionsLimit:     connLimit,
			TotalDownloaded:        qbt.Downloaded,
			TotalDownloadedSession: st.BytesReadData.Int64(),
			TotalUploaded:          qbt.Uploaded,
			TotalUploadedSession:   st.BytesWrittenData.Int64(),
			TotalWasted:            st.BytesReadData.Int64() - st.BytesReadUsefulData.Int64(),
			DlSpeed:                qbt.Dlspeed,
			DlSpeedAvg:             -1,
			UpSpeed:                qbt.Upspeed,
			UpSpeedAvg:             -1,
			DlLimit:                -1,
			UpLimit:                -1,
			Seeds:                  qbt.NumSeeds,
			SeedsTotal:             qbt.NumSeeds,
			Peers:                  qbt.NumLeechs,
			PeersTotal:             qbt.NumLeechs,
			ShareRatio:             qbt.Ratio,
			TotalSize:              qbt.TotalSize,
			PiecesNum:              ts.TotalPieces,
			PieceSize:              ts.PieceSize,
			AdditionDate:           qbt.AddedOn,
			CompletionDate:         qbt.CompletionOn,
			CreationDate:           -1,
			LastSeen:               -1,
			HasMetadata:            qbt.State != qBitStateMetadata,
			Progress:               qbt.Progress,
		}
		// nothing is downloaded before it's read, so it has been complete since it was added
		if p.HasMetadata && qbt.AmountLeft == 0 {
			p.SeedingTime = p.TimeElapsed
		}
		for _, run := range ts.PieceChunks {
			if run.Status == torrent.Complete {
				p.PiecesHave += run.NumPieces
			}
		}
		c.JSON(http.StatusOK, p)
	}
}

// qBitFile is a torrent's file in qBittorrent API format.
type qBitFile struct {
	Index        int     `json:"index"`
	Name         string  `json:"name"`
	Size         int64   `json:"size"`
	Progress     float64 `json:"progress"`
	Priority     int     `json:"priority"`
	Availability float64 `json:"availability"`
}

// fileChooser is what the handlers for a torrent's files need. *torrent.Service satisfies it.
type fileChooser interface {
	keepLister
	Files(hash string) ([]torrent.TorrentFile, error)
	ListFiles(hash string, numbers []int, listed bool) error
}

func qBitTorrentsFilesHandler(s fileChooser) gin.HandlerFunc {
	return func(c *gin.Context) {
		hash := strings.ToLower(c.Request.FormValue("hash"))
		files, err := s.Files(hash)
		if err != nil {
			qBitFilesError(c, err)
			return
		}
		kept, saving := s.Keeps()[hash]
		saving = saving && kept.State != torrent.KeepDone && kept.From == ""
		resp := make([]qBitFile, 0, len(files))
		for i, f := range files {
			// complete, as in torrents/info: a file can be read as soon as it's known
			qf := qBitFile{Index: i, Name: f.Path, Size: f.Size, Progress: 1, Availability: 1}
			if f.Listed {
				qf.Priority = 1
			}
			// but while it's being saved to disk, as much as is written
			if saving && f.Size > 0 {
				qf.Progress = float64(kept.Files[i]) / float64(f.Size)
			}
			resp = append(resp, qf)
		}
		c.JSON(http.StatusOK, resp)
	}
}

// qBitTorrentsFilePrioHandler leaves the files given priority 0, which qBittorrent wouldn't
// download, out of the torrent's folder. Nothing here is downloaded before it's read, so every
// other priority is the same.
func qBitTorrentsFilePrioHandler(s fileChooser) gin.HandlerFunc {
	return func(c *gin.Context) {
		prio, err := strconv.Atoi(c.PostForm("priority"))
		if err != nil || prio < 0 {
			c.String(http.StatusBadRequest, "Priority is not valid")
			return
		}
		var numbers []int
		for id := range strings.SplitSeq(c.PostForm("id"), "|") {
			n, err := strconv.Atoi(id)
			if err != nil {
				c.String(http.StatusBadRequest, "File IDs must be integers")
				return
			}
			numbers = append(numbers, n)
		}
		if err := s.ListFiles(strings.ToLower(c.PostForm("hash")), numbers, prio > 0); err != nil {
			qBitFilesError(c, err)
			return
		}
		c.String(http.StatusOK, "")
	}
}

// qBitFilesError answers with the status that qBittorrent has for err.
func qBitFilesError(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, torrent.ErrTorrentNotFound):
		status = http.StatusNotFound
	case errors.Is(err, torrent.ErrNoMetadata), errors.Is(err, torrent.ErrNoSuchFile):
		status = http.StatusConflict
	default:
		log.Error().Err(err).Msg("error with a torrent's files via qBit API")
	}
	c.String(status, err.Error())
}

const (
	// maxAddBody bounds a torrents/add request: magnets and .torrent files, which even for
	// very large torrents are a few MB
	maxAddBody = 64 << 20
	// maxAddsAtOnce is how many of one request's torrents are added at a time: each can wait
	// up to add_timeout for its metadata, so one after another a request of several could
	// take minutes
	maxAddsAtOnce = 8
)

func qBitTorrentsAddHandler(s torrentService) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxAddBody)
		// .torrent files arrive as multipart parts, which Sonarr and Radarr send for indexers
		// that serve files rather than magnets
		form, formErr := c.MultipartForm()
		if tooLarge := (*http.MaxBytesError)(nil); errors.As(formErr, &tooLarge) {
			c.String(http.StatusRequestEntityTooLarge, "Fails.")
			return
		}
		urls := c.PostForm("urls")
		category := c.PostForm("category")
		if category == "" {
			category = "torrents" // Default route
		}

		var adds []func() error
		for _, m := range strings.Split(urls, "\n") {
			m = strings.TrimSpace(m)
			if m == "" {
				continue
			}
			adds = append(adds, func() error {
				err := s.AddMagnet(category, m)
				if err != nil {
					log.Error().Err(err).Str("category", category).Msg("error adding magnet via qBit API")
				}
				return err
			})
		}

		if formErr == nil {
			// as in qBittorrent, whatever the field is called: its Python client doesn't use
			// "torrents". By name, as the form doesn't keep the order they were sent in.
			for _, field := range slices.Sorted(maps.Keys(form.File)) {
				for _, fh := range form.File[field] {
					adds = append(adds, func() error {
						err := addTorrentFile(s, category, fh)
						if err != nil {
							log.Error().Err(err).Str("category", category).Str("file", fh.Filename).Msg("error adding torrent file via qBit API")
						}
						return err
					})
				}
			}
		}

		succeeded, firstErr := addAll(adds)
		if succeeded == 0 {
			if firstErr != nil {
				c.String(http.StatusInternalServerError, firstErr.Error())
				return
			}
			// nothing to add: qBittorrent answers Fails., which the *arr apps treat as a
			// failed grab rather than a download that never appears
			c.String(http.StatusOK, "Fails.")
			return
		}
		c.String(http.StatusOK, "Ok.")
	}
}

// addAll runs adds, up to maxAddsAtOnce at a time, and reports how many succeeded and the
// error of the first, in request order, that didn't, so the answer doesn't depend on timing.
func addAll(adds []func() error) (succeeded int, firstErr error) {
	errs := make([]error, len(adds))
	var (
		wg  sync.WaitGroup
		sem = make(chan struct{}, maxAddsAtOnce)
	)
	for i, add := range adds {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			errs[i] = add()
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err == nil {
			succeeded++
		} else if firstErr == nil {
			firstErr = err
		}
	}
	return succeeded, firstErr
}

// qBitTorrentsSetLocationHandler saves torrents' files to a folder for good, where qBittorrent
// would move them there, or has them stream when that's in the mount. It answers as qBittorrent
// 4.3.5 does: hashes it doesn't have are skipped, and the files follow in the background.
func qBitTorrentsSetLocationHandler(s torrentService, who *askers, fusePath string) gin.HandlerFunc {
	return func(c *gin.Context) {
		var missing []string
		for _, key := range []string{"hashes", "location"} {
			if _, sent := qBitParam(c, key); !sent {
				missing = append(missing, key)
			}
		}
		if len(missing) > 0 {
			c.String(http.StatusBadRequest, "Missing required parameters: "+strings.Join(missing, ", "))
			return
		}
		location := strings.TrimSpace(c.PostForm("location"))
		if location == "" {
			c.String(http.StatusBadRequest, "Save path cannot be empty")
			return
		}
		hashes := strings.FieldsFunc(strings.ToLower(c.PostForm("hashes")), func(r rune) bool { return r == '|' })
		others, err := stream(s, fusePath, who.category(c), hashes, location)
		if err == nil && (len(others) > 0 || len(hashes) == 0) {
			err = s.SetLocation(others, location)
		}
		status := http.StatusInternalServerError
		switch {
		case err == nil:
			c.String(http.StatusOK, "")
			return
		case errors.Is(err, torrent.ErrSaveFolder), errors.Is(err, torrent.ErrSaveNotWritable):
			status = http.StatusForbidden
		case errors.Is(err, torrent.ErrSaveMake), errors.Is(err, torrent.ErrSaved):
			status = http.StatusConflict
		}
		log.Warn().Err(err).Str("location", location).Msg("torrents weren't saved to the folder asked for via qBit API")
		msg := err.Error()
		c.String(status, strings.ToUpper(msg[:1])+msg[1:])
	}
}

// stream has the torrents stream that location is the place in the mount of, which is where an app has
// qBittorrent move one it doesn't want saved, and returns the others.
func stream(s torrentService, mount, category string, hashes []string, location string) (others []string, err error) {
	at, mount := path.Clean(filepath.ToSlash(location)), path.Clean(filepath.ToSlash(mount))
	for _, h := range hashes {
		routes := s.RoutesOf(h)
		i := slices.IndexFunc(routes, func(r string) bool { return at == path.Join(mount, r) })
		var route string
		switch {
		case i >= 0:
			route = routes[i]
		case at != mount || len(routes) == 0:
			others = append(others, h)
			continue
		case slices.Contains(routes, category):
			route = category
		}
		if err := s.Stream(h, route); err != nil {
			return nil, err
		}
	}
	return others, nil
}

func qBitTorrentsDeleteHandler(s torrentService, who *askers) gin.HandlerFunc {
	return func(c *gin.Context) {
		hashes := c.PostForm("hashes")
		// qBit sends hashes separated by |
		hashList := strings.Split(hashes, "|")

		files := strings.EqualFold(c.PostForm("deleteFiles"), "true") // which are only those saved to disk
		category := who.category(c)

		var firstErr error
		for _, h := range hashList {
			h = strings.ToLower(strings.TrimSpace(h))
			if h == "" {
				continue
			}
			err := s.RemoveFor(category, h, files)
			// qBittorrent skips the hashes it doesn't have. Its "all" isn't supported here, so
			// that isn't answered as if everything had gone.
			if err == nil || errors.Is(err, torrent.ErrTorrentNotFound) && h != "all" {
				continue
			}
			log.Error().Err(err).Str("hash", h).Msg("error deleting torrent via qBit API")
			firstErr = cmp.Or(firstErr, err)
		}

		if firstErr != nil {
			c.String(http.StatusInternalServerError, firstErr.Error())
			return
		}
		c.String(http.StatusOK, "Ok.")
	}
}

func qBitSyncMaindataHandler(ss *torrent.Stats, s keepLister, cs *categoryStore, routes []*config.Route, fusePath string) gin.HandlerFunc {
	folders := config.SaveFolders(routes)
	return func(c *gin.Context) {
		categories := make(map[string]gin.H)
		for _, r := range routes {
			savePath := categoryPath(r.Name, fusePath, folders)
			categories[r.Name] = gin.H{"name": r.Name, "savePath": savePath}
		}
		cs.mu.RLock()
		for cat := range cs.cats {
			savePath := categoryPath(cat, fusePath, folders)
			categories[cat] = gin.H{"name": cat, "savePath": savePath}
		}
		cs.mu.RUnlock()
		for _, name := range ss.RouteNames() {
			if _, exists := categories[name]; !exists {
				savePath := categoryPath(name, fusePath, folders)
				categories[name] = gin.H{"name": name, "savePath": savePath}
			}
		}

		torrentsMap := make(map[string]qBitTorrent)
		torrents := ss.GetAllTorrents()
		keeps := keepsOf(s)
		var totalDownloadData int64
		var totalUploadData int64

		for hash, t := range torrents {
			st := t.Stats()
			totalDownloadData += st.BytesReadData.Int64()
			totalUploadData += st.BytesWrittenData.Int64()

			ts, err := ss.BriefOf(hash)
			if err != nil {
				// removed between listing and reading its stats
				continue
			}
			torrentsMap[hash] = newQBitTorrent(t, ts, ss.GetRouteFromHash(hash), fusePath, keeps)
		}

		gs := ss.GlobalStats()
		var globalDlSpeed int64
		var globalUpSpeed int64
		if gs.TimePassed > 0 {
			globalDlSpeed = int64(float64(gs.DownloadedBytes) / gs.TimePassed)
			globalUpSpeed = int64(float64(gs.UploadedBytes) / gs.TimePassed)
		}

		serverState := gin.H{
			"connection_status":    "connected",
			"dht_nodes":            0,
			"dl_info_data":         totalDownloadData,
			"dl_info_speed":        globalDlSpeed,
			"dl_rate_limit":        0,
			"up_info_data":         totalUploadData,
			"up_info_speed":        globalUpSpeed,
			"up_rate_limit":        0,
			"refresh_interval":     2000,
			"queueing_enabled":     false,
			"use_alt_speed_limits": false,
		}

		c.JSON(http.StatusOK, gin.H{
			"rid":          0,
			"full_update":  true,
			"torrents":     torrentsMap,
			"categories":   categories,
			"tags":         []string{},
			"server_state": serverState,
		})
	}
}

func qBitTransferSpeedLimitsModeHandler(c *gin.Context) {
	c.String(http.StatusOK, "0")
}

func addTorrentFile(s torrentService, category string, fh *multipart.FileHeader) error {
	f, err := fh.Open()
	if err != nil {
		return err
	}
	defer f.Close()

	mi, err := metainfo.Load(f)
	if err != nil {
		return fmt.Errorf("reading %s: %w", fh.Filename, err)
	}
	return s.AddTorrentMetaInfo(category, mi)
}
