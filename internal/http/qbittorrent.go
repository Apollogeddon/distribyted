package http

import (
	"cmp"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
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

// routes are the ones loaded at startup: re-reading the config file on every poll cost a
// parse per request, and regenerated the file with a new password if it had been removed
func qBitTorrentsCategoriesHandler(cs *categoryStore, routes []*config.Route, ss *torrent.Stats, fusePath string) gin.HandlerFunc {
	return func(c *gin.Context) {
		resp := make(map[string]gin.H)

		// First, add all explicitly configured routes
		for _, r := range routes {
			savePath := fusePath
			if r.Name != "" {
				savePath = fusePath + "/" + r.Name
			}
			resp[r.Name] = gin.H{
				"name":     r.Name,
				"savePath": savePath,
			}
		}

		// Add dynamically created categories
		cs.mu.RLock()
		for cat := range cs.cats {
			savePath := fusePath
			if cat != "" {
				savePath = fusePath + "/" + cat
			}
			resp[cat] = gin.H{
				"name":     cat,
				"savePath": savePath,
			}
		}
		cs.mu.RUnlock()

		// Also add any routes that have active torrents
		routes := ss.RoutesStats()
		for _, r := range routes {
			if _, exists := resp[r.Name]; !exists {
				savePath := fusePath
				if r.Name != "" {
					savePath = fusePath + "/" + r.Name
				}
				resp[r.Name] = gin.H{
					"name":     r.Name,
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

func qBitTorrentsInfoHandler(ss *torrent.Stats, fusePath string) gin.HandlerFunc {
	return func(c *gin.Context) {
		categoryFilter := c.Query("category")

		var torrents map[string]fs.Torrent
		if categoryFilter != "" && categoryFilter != "all" {
			torrents = ss.GetTorrentsInRoute(categoryFilter)
		} else {
			torrents = ss.GetAllTorrents()
		}

		resp := make([]qBitTorrent, 0)
		now := time.Now().Unix()

		for hash, t := range torrents {
			ts, err := ss.Stats(hash)
			if err != nil {
				// removed between listing and reading its stats
				continue
			}
			info := t.Info()
			name := t.Name()
			size := int64(0)
			progress := 0.0
			state := "stalledDL"

			// Determine category: if filtering by category, use that.
			// Otherwise, use the first route found (GetRouteFromHash).
			category := categoryFilter
			if category == "" || category == "all" {
				category = ss.GetRouteFromHash(hash)
			}

			var dlSpeed int64
			var upSpeed int64
			if ts.TimePassed > 0 {
				dlSpeed = int64(float64(ts.DownloadedBytes) / ts.TimePassed)
				upSpeed = int64(float64(ts.UploadedBytes) / ts.TimePassed)
			}

			if info != nil {
				size = info.TotalLength()
				progress = 1.0 // Always 100% if we have metadata to satisfy Radarr/Sonarr
				state = "uploading"
			}

			// Map distribyted torrent to qBit format
			savePath := fusePath
			if category != "" {
				savePath = fusePath + "/" + category
			}

			qbt := qBitTorrent{
				Hash:           hash,
				Name:           name,
				Size:           size,
				Progress:       progress,
				State:          state,
				SavePath:       savePath,
				ContentPath:    savePath + "/" + name,
				Category:       category,
				Tracker:        "",
				Tags:           "",
				AddedOn:        now,
				CompletionOn:   now,
				AmountLeft:     0,
				Completed:      size,
				TotalSize:      size,
				Ratio:          1.0,
				Eta:            0,
				Uploaded:       0,
				Downloaded:     size,
				Availability:   1.0,
				SequentialDl:   false,
				FirstLastPiece: false,
				LastActivity:   now,
				Dlspeed:        dlSpeed,
				Upspeed:        upSpeed,
				NumSeeds:       ts.Seeders,
				NumLeechs:      ts.Peers - ts.Seeders,
			}
			resp = append(resp, qbt)
		}

		c.JSON(http.StatusOK, resp)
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
	Files(hash string) ([]torrent.TorrentFile, error)
	ListFiles(hash string, numbers []int, listed bool) error
}

func qBitTorrentsFilesHandler(s fileChooser) gin.HandlerFunc {
	return func(c *gin.Context) {
		files, err := s.Files(strings.ToLower(c.Request.FormValue("hash")))
		if err != nil {
			qBitFilesError(c, err)
			return
		}
		resp := make([]qBitFile, 0, len(files))
		for i, f := range files {
			// always complete, as in torrents/info: a file can be read as soon as it's known
			qf := qBitFile{Index: i, Name: f.Path, Size: f.Size, Progress: 1, Availability: 1}
			if f.Listed {
				qf.Priority = 1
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
		// .torrent files arrive as multipart "torrents" parts, which Sonarr and Radarr
		// send for indexers that serve files rather than magnets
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
			for _, fh := range form.File["torrents"] {
				adds = append(adds, func() error {
					err := addTorrentFile(s, category, fh)
					if err != nil {
						log.Error().Err(err).Str("category", category).Str("file", fh.Filename).Msg("error adding torrent file via qBit API")
					}
					return err
				})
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

func qBitTorrentsDeleteHandler(s torrentService) gin.HandlerFunc {
	return func(c *gin.Context) {
		hashes := c.PostForm("hashes")
		// qBit sends hashes separated by |
		hashList := strings.Split(hashes, "|")

		var firstErr error
		for _, h := range hashList {
			h = strings.ToLower(strings.TrimSpace(h))
			if h == "" {
				continue
			}
			err := s.RemoveFromHashOnly(h)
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

func qBitSyncMaindataHandler(ss *torrent.Stats, cs *categoryStore, routes []*config.Route, fusePath string) gin.HandlerFunc {
	return func(c *gin.Context) {
		categories := make(map[string]gin.H)
		for _, r := range routes {
			savePath := fusePath
			if r.Name != "" {
				savePath = fusePath + "/" + r.Name
			}
			categories[r.Name] = gin.H{"name": r.Name, "savePath": savePath}
		}
		cs.mu.RLock()
		for cat := range cs.cats {
			savePath := fusePath
			if cat != "" {
				savePath = fusePath + "/" + cat
			}
			categories[cat] = gin.H{"name": cat, "savePath": savePath}
		}
		cs.mu.RUnlock()
		routes := ss.RoutesStats()
		for _, r := range routes {
			if _, exists := categories[r.Name]; !exists {
				savePath := fusePath
				if r.Name != "" {
					savePath = fusePath + "/" + r.Name
				}
				categories[r.Name] = gin.H{"name": r.Name, "savePath": savePath}
			}
		}

		torrentsMap := make(map[string]qBitTorrent)
		torrents := ss.GetAllTorrents()
		var totalDownloadData int64
		var totalUploadData int64
		now := time.Now().Unix()

		for hash, t := range torrents {
			st := t.Stats()
			totalDownloadData += st.BytesReadData.Int64()
			totalUploadData += st.BytesWrittenData.Int64()

			ts, _ := ss.Stats(hash)
			info := t.Info()
			name := t.Name()
			size := int64(0)
			progress := 0.0
			state := "stalledDL"

			category := ss.GetRouteFromHash(hash)
			var dlSpeed int64
			var upSpeed int64
			numSeeds := 0
			numLeechs := 0
			if ts != nil {
				if ts.TimePassed > 0 {
					dlSpeed = int64(float64(ts.DownloadedBytes) / ts.TimePassed)
					upSpeed = int64(float64(ts.UploadedBytes) / ts.TimePassed)
				}
				numSeeds = ts.Seeders
				numLeechs = ts.Peers - ts.Seeders
			}

			if info != nil {
				size = info.TotalLength()
				progress = 1.0
				state = "uploading"
			}

			savePath := fusePath
			if category != "" {
				savePath = fusePath + "/" + category
			}

			qbt := qBitTorrent{
				Hash:           hash,
				Name:           name,
				Size:           size,
				Progress:       progress,
				State:          state,
				SavePath:       savePath,
				ContentPath:    savePath + "/" + name,
				Category:       category,
				Tracker:        "",
				Tags:           "",
				AddedOn:        now,
				CompletionOn:   now,
				AmountLeft:     0,
				Completed:      size,
				TotalSize:      size,
				Ratio:          1.0,
				Eta:            0,
				Uploaded:       0,
				Downloaded:     size,
				Availability:   1.0,
				SequentialDl:   false,
				FirstLastPiece: false,
				LastActivity:   now,
				Dlspeed:        dlSpeed,
				Upspeed:        upSpeed,
				NumSeeds:       numSeeds,
				NumLeechs:      numLeechs,
			}
			torrentsMap[hash] = qbt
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
