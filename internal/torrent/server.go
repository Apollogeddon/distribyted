package torrent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"github.com/fsnotify/fsnotify"
	"github.com/rs/zerolog"

	"github.com/Apollogeddon/distribyted/internal/config"
	"github.com/Apollogeddon/distribyted/internal/fs"
	dlog "github.com/Apollogeddon/distribyted/internal/log"
)

type ServerState int

const (
	UNKNOWN ServerState = iota
	SEEDING
	READING
	UPDATING
	STOPPED
	ERROR
)

func (ss ServerState) String() string {
	return [...]string{"Unknown", "Seeding", "Reading", "Updating", "Stopped", "Error"}[ss]
}

type ServerInfo struct {
	Magnet    string `json:"magnetUri"`
	UpdatedAt int64  `json:"updatedAt"`
	Name      string `json:"name"`
	Folder    string `json:"folder"`
	State     string `json:"state"`
	Peers     int    `json:"peers"`
	Seeds     int    `json:"seeds"`
}

type Server struct {
	cfg *config.Server
	log zerolog.Logger

	fw *fsnotify.Watcher

	muEvents    sync.Mutex
	eventsCount uint64

	c  *torrent.Client
	pc storage.PieceCompletion

	mu sync.RWMutex
	t  *torrent.Torrent
	si ServerInfo
	// paused is whether the folder is sent to nobody
	paused bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func NewServer(c *torrent.Client, pc storage.PieceCompletion, cfg *config.Server) *Server {
	l := dlog.Logger("server").With().Str(dlog.KeyName, cfg.Name).Logger()
	ctx, cancel := context.WithCancel(context.Background())

	return &Server{
		cfg:    cfg,
		log:    l,
		c:      c,
		pc:     pc,
		ctx:    ctx,
		cancel: cancel,
	}
}

func (s *Server) Start() error {
	s.log.Info().Msg("starting new server folder")
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(s.cfg.Path, 0o750); err != nil {
		_ = w.Close()
		return fmt.Errorf("error creating server folder: %s. Error: %w", s.cfg.Path, err)
	}

	if err := filepath.Walk(s.cfg.Path, s.watchFolderWalkFunc(w)); err != nil {
		_ = w.Close()
		return err
	}

	s.fw = w
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()

		if err := s.makeMagnet(); err != nil {
			s.updateState(ERROR)
			s.log.Error().Err(err).Msg("error generating magnet on start")
		}

		s.watch()
	}()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()

		for {
			select {
			case event, ok := <-w.Events:
				if !ok {
					return
				}

				s.log.Info().Str(dlog.KeyFile, event.Name).Str(dlog.KeyOp, event.Op.String()).Msg("file changed inside server folder")
				// fsnotify doesn't watch subfolders by itself: watch a new one, and anything
				// already inside it, so changes there are seen too
				if event.Has(fsnotify.Create) {
					if fi, err := os.Stat(event.Name); err == nil && fi.IsDir() {
						_ = filepath.Walk(event.Name, s.watchFolderWalkFunc(w))
					}
				}
				s.addEvent(1)
			case err, ok := <-w.Errors:
				if !ok {
					return
				}

				s.updateState(STOPPED)
				s.log.Error().Err(err).Msg("error watching server folder")
			case <-s.ctx.Done():
				return
			}
		}
	}()

	s.log.Info().Msg("server folder started")

	return nil
}

// watchFolderWalkFunc returns the filepath.WalkFunc used to seed the fsnotify
// watcher on startup. info is nil whenever err is set (e.g. a permission
// error or a file removed mid-walk), so err must be checked first; a single
// bad entry must not stop the watcher for the rest of the folder.
func (s *Server) watchFolderWalkFunc(w *fsnotify.Watcher) filepath.WalkFunc {
	return func(path string, info os.FileInfo, err error) error {
		if err != nil {
			s.log.Warn().Err(err).Str(dlog.KeyPath, path).Msg("skipping unreadable path while scanning server folder")
			return nil
		}

		if info.Mode().IsDir() {
			s.log.Debug().Str(dlog.KeyPath, path).Msg("adding new folder")
			if err := w.Add(path); err != nil {
				s.log.Warn().Err(err).Str(dlog.KeyPath, path).Msg("could not watch folder")
			}
		}

		return nil
	}
}

func (s *Server) watch() {
	s.log.Info().Msg("starting watcher")
	interval := time.Duration(s.cfg.WatcherInterval) * time.Second
	if interval == 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			ec := s.popEvents()
			if ec == 0 {
				continue
			}

			if err := s.makeMagnet(); err != nil {
				s.updateState(ERROR)
				s.log.Error().Err(err).Msg("error generating magnet")
			}
		}
	}
}

func (s *Server) makeMagnet() error {
	s.log.Info().Msg("starting serving new torrent")

	info := metainfo.Info{
		PieceLength: 2 << 18,
	}

	s.updateState(READING)

	if err := info.BuildFromFilePath(s.cfg.Path); err != nil {
		return err
	}

	s.updateState(UPDATING)

	if len(info.Files) == 0 {
		s.mu.Lock()
		s.si.Magnet = ""
		s.si.Folder = s.cfg.Path
		s.si.Name = s.cfg.Name
		s.si.UpdatedAt = time.Now().Unix()
		s.mu.Unlock()
		s.log.Info().Msg("not creating magnet from empty folder")

		s.updateState(STOPPED)
		return nil
	}

	mi := metainfo.MetaInfo{
		InfoBytes: bencode.MustMarshal(info),
	}

	ih := mi.HashInfoBytes()

	add := func() *torrent.Torrent {
		to, _ := s.c.AddTorrentOpt(torrent.AddTorrentOpts{
			InfoHash: ih,
			Storage: storage.NewFileOpts(storage.NewFileClientOpts{
				ClientBaseDir: s.cfg.Path,
				FilePathMaker: func(opts storage.FilePathMakerOpts) string {
					return filepath.Join(opts.File.Path...)
				},
				TorrentDirMaker: nil,
				PieceCompletion: s.pc,
			}),
		})
		return to
	}
	to := add()
	// the folder is back to contents whose torrent is waiting to be dropped: keep it, and add
	// it again if it was dropped as it was added
	keepTorrent(ih.HexString())
	if isClosed(TorrentWrapper{to}) {
		to = add()
	}

	s.mu.RLock()
	s.pauseLocked(to)
	s.mu.RUnlock()

	tks := s.trackers()

	err := to.MergeSpec(&torrent.TorrentSpec{
		AddTorrentOpts: torrent.AddTorrentOpts{
			InfoBytes: mi.InfoBytes,
		},
		Trackers: [][]string{tks},
	})
	if err != nil {
		return err
	}

	m := metainfo.Magnet{
		InfoHash:    ih,
		DisplayName: s.cfg.Name,
		Trackers:    tks,
	}

	s.mu.Lock()
	// the folder changed, so the torrent describing its old contents is gone: seeding it
	// on would serve pieces that no longer match its hashes
	if old := s.t; old != nil && old.InfoHash() != ih {
		fs.DropWhenIdle(old.InfoHash().HexString(), old.Drop)
	}
	s.t = to
	s.pauseLocked(to)
	s.si.Magnet = m.String()
	s.si.Folder = s.cfg.Path
	s.si.Name = s.cfg.Name
	s.si.UpdatedAt = time.Now().Unix()
	s.mu.Unlock()
	s.updateState(SEEDING)

	s.log.Info().Str(dlog.KeyHash, ih.HexString()).Msg("new torrent is ready")

	return nil
}

// pause stops sending the folder to others, or goes on with it.
func (s *Server) pause(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paused = on
	if s.t != nil {
		s.pauseLocked(s.t)
	}
}

func (s *Server) pauseLocked(t *torrent.Torrent) {
	if s.paused {
		t.DisallowDataUpload()
	} else {
		t.AllowDataUpload()
	}
}

func (s *Server) updateState(ss ServerState) {
	s.mu.Lock()
	s.si.State = ss.String()
	s.mu.Unlock()
}

func (s *Server) addEvent(n uint64) {
	s.muEvents.Lock()
	defer s.muEvents.Unlock()
	s.eventsCount += n
}

func (s *Server) popEvents() uint64 {
	s.muEvents.Lock()
	defer s.muEvents.Unlock()
	ec := s.eventsCount
	s.eventsCount = 0
	return ec
}

func (s *Server) trackers() []string {
	// only the configured list: trackers can't be loaded from a URL yet
	return s.cfg.Trackers
}

func (s *Server) Close() error {
	if s.cancel != nil {
		s.cancel()
	}

	var err error
	if s.fw != nil {
		err = s.fw.Close()
	}
	s.wg.Wait()

	return err
}

func (s *Server) Info() ServerInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.t != nil {
		st := s.t.Stats()
		s.si.Peers = st.TotalPeers
		s.si.Seeds = st.ConnectedSeeders
	}

	return s.si
}
