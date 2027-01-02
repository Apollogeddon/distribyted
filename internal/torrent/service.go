package torrent

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Apollogeddon/distribyted/internal/config"

	"github.com/anacrolix/chansync/events"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/rs/zerolog"

	"github.com/Apollogeddon/distribyted/internal/fs"
	dlog "github.com/Apollogeddon/distribyted/internal/log"
	"github.com/Apollogeddon/distribyted/internal/torrent/loader"
)

type TorrentClient interface {
	AddTorrentFromFile(string) (fs.Torrent, error)
	AddTorrent(*metainfo.MetaInfo) (fs.Torrent, error)
	AddMagnet(string) (fs.Torrent, error)
	// AddMagnetWithInfo adds a magnet with its info dictionary already known, so its
	// files are there at once. It fails if info isn't the magnet's.
	AddMagnetWithInfo(m string, info []byte) (fs.Torrent, error)
	Torrent(metainfo.Hash) (fs.Torrent, bool)
	Close()
}

type TorrentWrapper struct {
	*torrent.Torrent
}

func (tw TorrentWrapper) GotInfo() <-chan struct{} {
	return tw.Torrent.GotInfo()
}

func (tw TorrentWrapper) InfoHash() metainfo.Hash {
	return tw.Torrent.InfoHash()
}

func (tw TorrentWrapper) SetPriority(index int, prio torrent.PiecePriority) {
	tw.Torrent.Piece(index).SetPriority(prio)
}

type ClientWrapper struct {
	*torrent.Client
}

func (tcw ClientWrapper) AddTorrentFromFile(p string) (fs.Torrent, error) {
	t, err := tcw.Client.AddTorrentFromFile(p)
	if err != nil {
		return nil, err
	}
	return TorrentWrapper{t}, nil
}

func (tcw ClientWrapper) AddTorrent(mi *metainfo.MetaInfo) (fs.Torrent, error) {
	t, err := tcw.Client.AddTorrent(mi)
	if err != nil {
		return nil, err
	}
	return TorrentWrapper{t}, nil
}

func (tcw ClientWrapper) AddMagnet(m string) (fs.Torrent, error) {
	t, err := tcw.Client.AddMagnet(m)
	if err != nil {
		return nil, err
	}
	return TorrentWrapper{t}, nil
}

func (tcw ClientWrapper) AddMagnetWithInfo(m string, info []byte) (fs.Torrent, error) {
	spec, err := torrent.TorrentSpecFromMagnetUri(m)
	if err != nil {
		return nil, err
	}
	spec.InfoBytes = info
	t, _, err := tcw.AddTorrentSpec(spec)
	if err != nil {
		return nil, err
	}
	return TorrentWrapper{t}, nil
}

func (tcw ClientWrapper) Torrent(h metainfo.Hash) (fs.Torrent, bool) {
	t, ok := tcw.Client.Torrent(h)
	if !ok {
		return nil, false
	}
	return TorrentWrapper{t}, true
}

func (tcw ClientWrapper) Close() {
	tcw.Client.Close()
}

type Service struct {
	c TorrentClient

	s *Stats

	mu  sync.Mutex
	fss map[string]fs.Filesystem
	// choosing is held while the files a torrent lists change, and while it's added with them.
	// Taken before mu.
	choosing sync.Mutex

	routeAddedListeners     []func(string, fs.Filesystem)
	torrentRemovedListeners []func(string)
	torrentAddedListeners   []func(string)
	onLinkAdded             func(string, string)
	// nextEpisode gets the episode after a nearly finished one ready (PrepareNextEpisodes)
	nextEpisode func(route, path string, lead int64)
	// plainArchives are the routes that show archives as files
	plainArchives map[string]bool
	onLinkRemoved func(string)

	loaders []loader.Loader
	db      loader.LoaderAdder
	// keeper saves torrents to disk, once KeepCopies was called
	keeper     *keeper
	keepLimits atomic.Pointer[KeepLimits]
	// pausing is held while which are paused changes, so that what they may send ends up matching it
	pausing sync.Mutex
	servers []*Server

	log                     zerolog.Logger
	addTimeout, readTimeout int
	continueWhenAddTimeout  bool
	responsiveReads         bool

	ctx    context.Context
	cancel context.CancelFunc
	loadWg sync.WaitGroup
	// loading counts what Load started, and loadFailed holds the hashes it couldn't add
	loading    LoadProgress
	loadFailed map[string]bool

	// adds is held while a torrent goes into its route or out of it, so that one removed while
	// it loads isn't put back when it's done. Taken before choosing and mu, and never while a
	// listener runs.
	adds sync.Mutex
	// adding are the torrents being added, by hash
	adding map[string][]*pendingAdd

	lastHealth map[string]healthState
	timings    *Timings
	// peersOffered is when each torrent was last given its saved peers (see offerPeers)
	peersOffered map[string]time.Time
	// dhtSearches are the torrents FindPeers is searching the DHT for
	dhtSearches map[string]bool
}

// pendingAdd is a torrent on its way into a route, which can wait for its metadata a long time.
type pendingAdd struct {
	hash, route string
	// kept is whether it's in the database, or will be. One from the configuration file or a
	// watched folder isn't, so it can't be removed: the next start would add it again.
	kept    bool
	removed chan struct{} // closed when it's removed
	stream  atomic.Bool   // it's to stream, whatever its route does (Stream)
}

func (p *pendingAdd) isRemoved() bool {
	select {
	case <-p.removed:
		return true
	default:
		return false
	}
}

var errRemovedWhileAdding = errors.New("the torrent was removed while it was being added")

// LoadProgress is how far the torrents added at a start have got.
type LoadProgress struct {
	Total   int
	Pending int // still loading, most waiting for a peer to send their metadata
	Failed  int // not loaded, and not tried again until the next start
}

type healthState struct {
	peers    int
	seeders  int
	progress string
}

func NewService(loaders []loader.Loader, db loader.LoaderAdder, stats *Stats, c TorrentClient, addTimeout, readTimeout int, continueWhenAddTimeout, responsiveReads bool, tm *Timings) *Service {
	l := dlog.Logger("torrent-service")
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		log:                    l,
		s:                      stats,
		c:                      c,
		fss:                    make(map[string]fs.Filesystem),
		loaders:                loaders,
		db:                     db,
		addTimeout:             addTimeout,
		readTimeout:            readTimeout,
		continueWhenAddTimeout: continueWhenAddTimeout,
		responsiveReads:        responsiveReads,
		ctx:                    ctx,
		cancel:                 cancel,
		lastHealth:             make(map[string]healthState),
		timings:                tm,
		peersOffered:           make(map[string]time.Time),
		dhtSearches:            make(map[string]bool),
		loadFailed:             make(map[string]bool),
		adding:                 make(map[string][]*pendingAdd),
		plainArchives:          make(map[string]bool),
	}

	// both loops read stats, which some callers, tests among them, don't give
	if stats != nil {
		go s.runHealthLogger()
		go s.runPeerRecorder()
	}

	return s
}

func (s *Service) runHealthLogger() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.logSwarmHealth()
		}
	}
}

func (s *Service) logSwarmHealth() {
	routes := s.s.RoutesStats()
	if len(routes) == 0 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, r := range routes {
		for _, t := range r.TorrentStats {
			completedPieces := 0
			for _, chunk := range t.PieceChunks {
				if chunk.Status == Complete {
					completedPieces += chunk.NumPieces
				}
			}

			progressVal := 0.0
			if t.TotalPieces > 0 {
				progressVal = float64(completedPieces) / float64(t.TotalPieces) * 100
			}
			progress := fmt.Sprintf("%.1f%%", progressVal)

			last, ok := s.lastHealth[t.Hash]
			if ok && last.progress == progress {
				continue
			}

			rate := 0.0
			if t.TimePassed > 0 {
				rate = float64(t.DownloadedBytes) / t.TimePassed
			}

			// Concise summary: [Route] Name: Peers (Seeders), DL Speed, Progress
			s.log.Info().
				Str(dlog.KeyRoute, r.Name).
				Str(dlog.KeyName, t.Name).
				Int("peers", t.Peers).
				Int("seeders", t.Seeders).
				Str("dl", fmt.Sprintf("%.2f MB/s", rate/1024/1024)).
				Str("progress", progress).
				Msg("swarm health summary")

			s.lastHealth[t.Hash] = healthState{
				peers:    t.Peers,
				seeders:  t.Seeders,
				progress: progress,
			}
		}
	}
}

func (s *Service) SetReadTimeout(t int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readTimeout = t
}

func (s *Service) addWait() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Duration(s.addTimeout) * time.Second
}

func (s *Service) SetAddTimeout(t int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addTimeout = t
}

func (s *Service) Load() (map[string]fs.Filesystem, error) {
	// Load from config
	s.log.Info().Msg("adding torrents from configuration")
	// every torrent loaded, by hash, to forget what's saved for any other
	loaded := make(map[string]bool)
	added, err := s.db.ListAdded()
	if err != nil {
		s.log.Warn().Err(err).Msg("reading when torrents were added")
	}
	for h, at := range added {
		s.s.SetAdded(h, at)
	}
	allKnown := true
	for _, loader := range s.loaders {
		known, err := s.load(loader, loaded)
		if err != nil {
			return nil, err
		}
		allKnown = allKnown && known
	}

	// Load from DB
	s.log.Info().Msg("adding torrents from database")
	known, err := s.load(s.db, loaded)
	if err != nil {
		s.log.Error().Err(err).Msg("error loading from database")
		return nil, err
	}
	if allKnown && known {
		s.forgetUnloaded(loaded)
	}

	// Return a snapshot, not the live map: every route key above was already
	// inserted synchronously (addRoute runs in load()'s loop, before any of
	// its magnets' background goroutines are spawned), but those goroutines
	// go on to call addTorrent -> addRoute again for the same routes well
	// after Load() returns. That's harmless by itself (existing keys, no
	// further writes), but the caller (main.go) ranges the returned map with
	// no access to s.mu at all, so any future change here that adds a
	// genuinely-async write path would turn "was always safe by
	// coincidence" into a real concurrent-map crash with no warning. A copy
	// costs nothing at startup and removes that foot-gun entirely.
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := make(map[string]fs.Filesystem, len(s.fss))
	for k, v := range s.fss {
		snapshot[k] = v
	}
	return snapshot, nil
}

// load adds every torrent l lists, in the background, recording each one's hash in
// loaded. It reports whether it could read every hash, which a .torrent file that can't
// be read prevents.
func (s *Service) load(l loader.Loader, loaded map[string]bool) (bool, error) {
	known := true
	list, err := l.ListMagnets()
	if err != nil {
		return false, err
	}
	s.log.Debug().Int("routes", len(list)).Msg("found magnets in loader")
	for r, ms := range list {
		s.log.Debug().Str("route", r).Int("magnets", len(ms)).Msg("loading magnets for route")
		s.addRoute(r)
		for _, m := range ms {
			hash := m
			if spec, err := metainfo.ParseMagnetUri(m); err == nil {
				hash = spec.InfoHash.HexString()
				loaded[hash] = true
			} else {
				known = false
			}
			// Run in background to avoid blocking Load()
			s.startLoad()
			p := s.startAdd(hash, r, l == s.db)
			go func(r, m string) {
				err := s.addMagnet(p, m, nil)
				if err != nil && !errors.Is(err, errRemovedWhileAdding) {
					s.log.Error().Err(err).Str("route", r).Msg("error loading magnet in background")
				}
				s.endLoad(hash, err)
			}(r, m)
		}
	}

	list, err = l.ListTorrentPaths()
	if err != nil {
		return false, err
	}
	for r, ms := range list {
		s.addRoute(r)
		for _, p := range ms {
			hash := p
			if mi, err := metainfo.LoadFromFile(p); err == nil {
				hash = mi.HashInfoBytes().HexString()
				loaded[hash] = true
			} else {
				known = false
			}
			s.startLoad()
			adding := s.startAdd(hash, r, false)
			go func(r, p string) {
				err := s.addTorrentPath(adding, p)
				if err != nil && !errors.Is(err, errRemovedWhileAdding) {
					s.log.Error().Err(err).Str("route", r).Msg("error loading torrent path in background")
				}
				s.endLoad(hash, err)
			}(r, p)
		}
	}

	return known, nil
}

func (s *Service) startLoad() {
	s.loadWg.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loading.Total++
	s.loading.Pending++
}

func (s *Service) endLoad(hash string, err error) {
	defer s.loadWg.Done()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loading.Pending--
	if err != nil && !errors.Is(err, errRemovedWhileAdding) {
		s.loadFailed[hash] = true
	}
}

// startAdd notes that a torrent is being added to a route, until endAdd.
func (s *Service) startAdd(hash, route string, kept bool) *pendingAdd {
	p := &pendingAdd{hash: hash, route: route, kept: kept, removed: make(chan struct{})}
	s.adds.Lock()
	defer s.adds.Unlock()
	s.adding[hash] = append(s.adding[hash], p)
	return p
}

func (s *Service) endAdd(p *pendingAdd) {
	s.adds.Lock()
	defer s.adds.Unlock()
	s.endAddLocked(p)
}

func (s *Service) endAddLocked(p *pendingAdd) {
	rest := slices.DeleteFunc(s.adding[p.hash], func(o *pendingAdd) bool { return o == p })
	if len(rest) == 0 {
		delete(s.adding, p.hash)
		return
	}
	s.adding[p.hash] = rest
}

// wantedLocked reports whether a torrent is in any route, or on its way into one.
func (s *Service) wantedLocked(hash string) bool {
	return len(s.s.GetRoutesFromHash(hash)) > 0 ||
		slices.ContainsFunc(s.adding[hash], func(p *pendingAdd) bool { return !p.isRemoved() })
}

// giveUp ends an add that didn't happen, so that the client doesn't go on fetching the metadata
// of a torrent no route wants.
func (s *Service) giveUp(p *pendingAdd, t fs.Torrent) {
	hash := t.InfoHash().HexString()
	s.adds.Lock()
	s.endAddLocked(p)
	wanted := s.wantedLocked(hash)
	if !wanted {
		s.timings.Forget(hash)
		fs.DropWhenIdle(hash, t.Drop)
	}
	s.adds.Unlock()
	s.unsave(p.route, hash, removeUnfinished)
}

// unsave ends saving a torrent for a route it's no longer in, and forgets it once nothing else
// wants it saved, with the files that which says.
func (s *Service) unsave(route, hash string, which removal) {
	if s.keeper == nil {
		return
	}
	s.keeper.routeLeft(hash, route, func() []string { return s.routesOf(hash) }, which)
}

func (s *Service) routesOf(hash string) []string {
	s.adds.Lock()
	defer s.adds.Unlock()
	in := s.s.GetRoutesFromHash(hash)
	for _, p := range s.adding[hash] {
		if !p.isRemoved() {
			in = append(in, p.route)
		}
	}
	return in
}

// Loading is how the torrents Load started adding are doing.
func (s *Service) Loading() LoadProgress {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.loading
	p.Failed = len(s.loadFailed)
	return p
}

// recordAdded keeps when a torrent was added. One already here keeps its time, or its lack of
// one: apps add again what they already have.
func (s *Service) recordAdded(hash string, already bool) {
	if already {
		return
	}
	now := time.Now()
	s.s.SetAdded(hash, now)
	s.s.settle(hash, now)
	if err := s.db.SaveAdded(hash, now); err != nil {
		s.log.Warn().Err(err).Str(dlog.KeyHash, hash).Msg("saving when the torrent was added")
	}
}

// has reports whether a torrent is in any route, or was added before and is still loading.
func (s *Service) has(hash string) bool {
	return s.s.GetRouteFromHash(hash) != "" || s.s.addedKnown(hash)
}

func (s *Service) AddMagnet(r, m string) error {
	if err := config.ValidateRouteName(r); err != nil {
		return err
	}
	if err := s.checkSaves(r); err != nil {
		return err
	}
	var hash string
	if spec, err := metainfo.ParseMagnetUri(m); err == nil {
		hash = spec.InfoHash.HexString()
	}
	already := s.has(hash)
	return s.addMagnet(s.startAdd(hash, r, true), m, func() error {
		if err := s.db.AddMagnet(r, m); err != nil {
			return err
		}
		s.recordAdded(hash, already)
		return nil
	})
}

// AddTorrentMetaInfo adds a torrent from its .torrent file, as Sonarr and Radarr upload
// for indexers that serve files rather than magnets. The client starts from the file's
// metadata instead of waiting for peers to send it; the database stores torrents as
// magnets, so it is persisted as the magnet the file describes.
func (s *Service) AddTorrentMetaInfo(r string, mi *metainfo.MetaInfo) error {
	if err := config.ValidateRouteName(r); err != nil {
		return err
	}
	if err := s.checkSaves(r); err != nil {
		return err
	}
	m, err := mi.MagnetV2()
	if err != nil {
		return fmt.Errorf("reading torrent file: %w", err)
	}
	magnet := m.String()

	hash := mi.HashInfoBytes().HexString()
	already := s.has(hash)
	add := func() (fs.Torrent, error) { return s.c.AddTorrent(mi) }
	return s.addTorrent(s.startAdd(hash, r, true), add, func() error {
		if err := s.db.AddMagnet(r, magnet); err != nil {
			return err
		}
		s.recordAdded(hash, already)
		return nil
	})
}

func (s *Service) ListLinks() (map[string]string, error) {
	return s.db.ListLinks()
}

func (s *Service) RemoveLink(path string) error {
	path = cleanRoute(path)

	if s.onLinkRemoved != nil {
		s.onLinkRemoved(path)
	}
	return s.db.RemoveLink(path)
}

func (s *Service) OnLinkAdded(f func(string, string)) {
	s.onLinkAdded = f
}

func (s *Service) OnLinkRemoved(f func(string)) {
	s.onLinkRemoved = f
}

func cleanRoute(r string) string {
	return path.Clean("/" + r)
}

func (s *Service) addTorrentPath(p *pendingAdd, file string) error {
	return s.addTorrent(p, func() (fs.Torrent, error) { return s.c.AddTorrentFromFile(file) }, nil)
}

func (s *Service) addMagnet(p *pendingAdd, m string, store func() error) error {
	return s.addTorrent(p, func() (fs.Torrent, error) { return s.addMagnetToClient(m) }, store)
}

// addMagnetToClient adds a magnet with the info dictionary saved when it was last added,
// if there is one, so its files are there without waiting for a peer to send it, which in
// a swarm with few seeders can take minutes or never happen. Saved info that doesn't
// match the magnet is dropped, and the magnet added as it is.
func (s *Service) addMagnetToClient(m string) (fs.Torrent, error) {
	spec, err := metainfo.ParseMagnetUri(m)
	if err != nil {
		return s.c.AddMagnet(m)
	}
	hash := spec.InfoHash.HexString()
	info, ok := s.db.LoadInfo(hash)
	if !ok {
		return s.c.AddMagnet(m)
	}
	t, err := s.c.AddMagnetWithInfo(m, info)
	if err == nil {
		return t, nil
	}
	s.log.Warn().Err(err).Str(dlog.KeyHash, hash).Msg("the saved torrent info doesn't match; getting it from peers")
	if err := s.db.ForgetInfo(hash); err != nil {
		s.log.Warn().Err(err).Str(dlog.KeyHash, hash).Msg("forgetting the saved torrent info")
	}
	return s.c.AddMagnet(m)
}

// forgetUnloaded forgets the info and peers saved for torrents not among loaded: those since taken
// out of the configuration file or a watched folder, which nothing removes from the
// database, or saved as they were being removed.
func (s *Service) forgetUnloaded(loaded map[string]bool) {
	saved, err := s.db.SavedHashes()
	if err != nil {
		s.log.Warn().Err(err).Msg("listing saved torrent info")
		return
	}
	for _, h := range saved {
		if loaded[h] {
			continue
		}
		s.log.Info().Str(dlog.KeyHash, h).Msg("forgetting what's saved for a torrent no longer loaded")
		if err := s.db.ForgetInfo(h); err != nil {
			s.log.Warn().Err(err).Str(dlog.KeyHash, h).Msg("forgetting the saved torrent info")
		}
		if err := s.db.ForgetPeers(h); err != nil {
			s.log.Warn().Err(err).Str(dlog.KeyHash, h).Msg("forgetting the torrent's good peers")
		}
		if err := s.db.ForgetUnlisted(h); err != nil {
			s.log.Warn().Err(err).Str(dlog.KeyHash, h).Msg("forgetting which of the torrent's files aren't listed")
		}
		s.forgetAdded(h)
		if s.keeper != nil {
			s.keeper.torrentRemoved(h, removeUnfinished)
		}
	}
}

func (s *Service) forgetAdded(hash string) {
	if err := s.db.ForgetAdded(hash); err != nil {
		s.log.Warn().Err(err).Str(dlog.KeyHash, hash).Msg("forgetting when the torrent was added")
	}
}

// saveInfoWhenGot saves t's info dictionary once it arrives, for a torrent whose add went
// on past its timeout. It gives up if t is dropped first, or on shutdown.
func (s *Service) saveInfoWhenGot(t fs.Torrent) {
	var closed <-chan struct{}
	if c, ok := t.(interface{ Closed() events.Done }); ok {
		closed = c.Closed()
	}
	select {
	case <-t.GotInfo():
		if hash := t.InfoHash().HexString(); s.has(hash) {
			s.s.settle(hash, time.Now())
		}
		s.saveInfo(t)
	case <-closed:
	case <-s.ctx.Done():
	}
}

// saveInfo keeps t's info dictionary for the next time it's added, unless it's kept already.
func (s *Service) saveInfo(t fs.Torrent) {
	mt, ok := t.(interface{ Metainfo() metainfo.MetaInfo })
	if !ok {
		return
	}
	hash := t.InfoHash().HexString()
	if _, ok := s.db.LoadInfo(hash); ok {
		return
	}
	info := mt.Metainfo().InfoBytes
	if len(info) == 0 {
		return
	}
	if err := s.db.SaveInfo(hash, info); err != nil {
		s.log.Warn().Err(err).Str(dlog.KeyHash, hash).Msg("saving the torrent info")
	}
}

func (s *Service) OnRouteAdded(f func(string, fs.Filesystem)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routeAddedListeners = append(s.routeAddedListeners, f)
}

// OnTorrentAdded registers a callback fired with a torrent's hash once it's in its route's
// files, with no lock held.
func (s *Service) OnTorrentAdded(f func(string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.torrentAddedListeners = append(s.torrentAddedListeners, f)
}

func (s *Service) OnTorrentRemoved(f func(string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.torrentRemovedListeners = append(s.torrentRemovedListeners, f)
}

// ShowArchivesAsFiles has routes show a .zip, .rar or .7z as the file it is, not as a folder of
// what's in it. Call it before Load.
func (s *Service) ShowArchivesAsFiles(routes ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range routes {
		s.plainArchives[r] = true
	}
}

func (s *Service) addRoute(r string) {
	s.s.AddRoute(r)

	// Add to filesystems
	folder := path.Join("/", r)
	s.mu.Lock()
	_, exists := s.fss[folder]
	var tfs *fs.TorrentFS
	var listeners []func(string, fs.Filesystem)
	if !exists {
		tfs = fs.NewTorrent(s.readTimeout, s.responsiveReads)
		tfs.OnFirstRead(s.timings.FirstRead)
		tfs.OnReadStart(s.offerPeersOnRead)
		tfs.OnEvicted(s.offerPeersOnEviction)
		tfs.OnNearEnd(func(hash, p string, lead int64) { s.nearEnd(r, hash, p, lead) })
		if s.plainArchives[r] {
			tfs.ShowArchivesAsFiles()
		}
		s.fss[folder] = tfs
		listeners = append(listeners, s.routeAddedListeners...)
	}
	s.mu.Unlock()

	// Listeners run with the lock released: in production one calls
	// ContainerFs.AddFS, crossing into a different mutex — holding s.mu
	// across that call risks lock-ordering deadlocks with any future path
	// that acquires ContainerFs's lock before calling back into Service.
	for _, f := range listeners {
		f(folder, tfs)
	}
}

// addTorrent adds the torrent add puts in the client to p's route, and stores it with store,
// unless that's nil. It ends p.
func (s *Service) addTorrent(p *pendingAdd, add func() (fs.Torrent, error), store func() error) error {
	defer s.endAdd(p)
	r := p.route
	if p.isRemoved() {
		return errRemovedWhileAdding
	}
	t, err := add()
	if err != nil {
		return err
	}
	hash := t.InfoHash().String()
	// added again before a deferred drop ran: keep it. The client hands back the torrent it
	// already has, so one being dropped as it was added is added again once the drop is done.
	keepTorrent(hash)
	if isClosed(t) {
		if t, err = add(); err != nil {
			return err
		}
	}
	s.timings.Added(hash, r, t.Name(), webseedCount(t), t)
	// peers that sent it data before, which can also send the metadata
	s.offerPeers(t)

	// only get info if name is not available
	if t.Info() == nil {
		s.log.Info().Str(dlog.KeyHash, hash).Msg("getting torrent info")
		select {
		case <-time.After(s.addWait()):
			s.log.Warn().Str(dlog.KeyHash, hash).Msg("timeout getting torrent info")
			// one the database already has goes on waiting: left out, it would be tried at every
			// start, yet no app could see it to remove it
			stored := p.kept && store == nil
			if !s.continueWhenAddTimeout && !stored {
				// the add failed, so the torrent mustn't stay in the client fetching
				// metadata, unless another route has it or wants it
				s.giveUp(p, t)
				return errors.New("timeout getting torrent info")
			}
			s.log.Info().Str(dlog.KeyHash, hash).Msg("ignoring timeout error and continuing in background")
			go s.saveInfoWhenGot(t)
		case <-t.GotInfo():
			s.timings.GotInfo(hash)
			s.log.Info().Str(dlog.KeyHash, hash).Msg("obtained torrent info")
		case <-p.removed:
			s.giveUp(p, t)
			return errRemovedWhileAdding
		case <-s.ctx.Done():
			return nil
		}

	} else {
		s.timings.GotInfo(hash)
	}

	if p.isRemoved() {
		s.giveUp(p, t)
		return errRemovedWhileAdding
	}
	// before it's in the route, where nothing may take it for one that streams
	if store != nil {
		if err := s.saveInRoute(p, hash); err != nil {
			s.giveUp(p, t)
			return err
		}
	}
	// it tells listeners of a new route, so not under the lock
	s.addRoute(r)
	listeners, err := s.putInRoute(p, hash, t, store)
	if errors.Is(err, errRemovedWhileAdding) {
		s.giveUp(p, t)
	}
	if err != nil {
		return err
	}
	s.pauseUpload(hash, t)

	name := "unknown"
	if t.Info() != nil {
		name = t.Info().Name
	}
	s.log.Info().Str(dlog.KeyName, name).Str(dlog.KeyRoute, r).Msg("torrent added")

	for _, l := range listeners {
		l(hash)
	}
	return nil
}

// putInRoute puts t in p's route, unless p was removed, and returns the listeners to tell.
func (s *Service) putInRoute(p *pendingAdd, hash string, t fs.Torrent, store func() error) ([]func(string), error) {
	s.adds.Lock()
	defer s.adds.Unlock()
	if p.isRemoved() {
		return nil, errRemovedWhileAdding
	}
	if t.Info() != nil {
		s.saveInfo(t)
	}
	s.s.Add(p.route, t)
	listeners, err := s.addToFiles(p.route, hash, t)
	if err == nil && store != nil {
		err = store()
	}
	return listeners, err
}

// addToFiles puts t in route r's files, and returns the listeners to tell.
func (s *Service) addToFiles(r, hash string, t fs.Torrent) ([]func(string), error) {
	s.choosing.Lock()
	defer s.choosing.Unlock()
	unlisted, err := s.db.LoadUnlisted(hash)
	if err != nil {
		s.log.Warn().Err(err).Str(dlog.KeyHash, hash).Msg("reading which of the torrent's files aren't listed")
	}

	folder := path.Join("/", r)
	s.mu.Lock()
	defer s.mu.Unlock()
	fsEntry, exists := s.fss[folder]
	if !exists {
		return nil, fmt.Errorf("error adding torrent to filesystem: route %s not found in map", folder)
	}
	tfs, ok := fsEntry.(*fs.TorrentFS)
	if !ok {
		return nil, fmt.Errorf("error adding torrent to filesystem: route %s has unexpected type %T", folder, fsEntry)
	}
	// before its files are there, or the folder would show all of them for a moment
	tfs.Unlist(hash, unlisted)
	tfs.AddTorrent(t)
	delete(s.loadFailed, hash)
	return append([]func(string){}, s.torrentAddedListeners...), nil
}

// keepTorrent is fs.KeepTorrent, which tests replace to drop a torrent as it's added.
var keepTorrent = fs.KeepTorrent

// isClosed reports whether t was dropped from the client.
func isClosed(t fs.Torrent) bool {
	c, ok := t.(interface{ Closed() events.Done })
	if !ok {
		return false
	}
	select {
	case <-c.Closed():
		return true
	default:
		return false
	}
}

// RemoveFromHash removes a torrent from a route and from the database, whether or not it has
// loaded. One that's only in the configuration file or a watched folder can't be removed.
func (s *Service) RemoveFromHash(r, h string) error {
	return s.removeFromHash(r, h, removeUnfinished)
}

// removeFromHash is RemoveFromHash. When no route has the torrent any more, files is which of
// those saved to disk for it go too.
func (s *Service) removeFromHash(r, h string, files removal) error {
	if err := config.ValidateRouteName(r); err != nil {
		return err
	}
	s.log.Info().Str(dlog.KeyRoute, r).Str(dlog.KeyHash, h).Msg("removing torrent")

	listeners, err := s.takeOut(r, h)
	if err != nil {
		return err
	}

	// Listeners run with the locks released, same as addRoute's
	// routeAddedListeners: a listener (e.g. cascading to ContainerFs) may
	// re-enter this Service, which would deadlock if they were still held.
	for _, f := range listeners {
		f(h)
	}
	s.unsave(r, h, files)
	return nil
}

// takeOut is RemoveFromHash but for telling the listeners, which it returns once no route has
// the torrent.
func (s *Service) takeOut(r, h string) ([]func(string), error) {
	s.adds.Lock()
	defer s.adds.Unlock()

	// Remove from db
	deleted, err := s.db.RemoveFromHash(r, h)
	if err != nil {
		return nil, err
	}
	for _, p := range s.adding[h] {
		if p.route == r && p.kept && !p.isRemoved() {
			close(p.removed)
			deleted = true
		}
	}

	if !deleted {
		return nil, fmt.Errorf("element with hash %v on route %v cannot be removed", h, r)
	}

	// Remove from stats
	s.s.Del(r, h)

	// Remove from fs
	folder := path.Join("/", r)

	s.mu.Lock()
	// a torrent being added to a new route can be removed before the route is there
	if fsEntry, exists := s.fss[folder]; exists {
		tfs, ok := fsEntry.(*fs.TorrentFS)
		if !ok {
			s.mu.Unlock()
			return nil, fmt.Errorf("error removing torrent from filesystem: route %s has unexpected type %T", folder, fsEntry)
		}
		tfs.RemoveTorrent(h)
	}

	// the same torrent can be in several routes; only the last removal drops it from the
	// client and tells the listeners, which remove it from every route's files
	if s.wantedLocked(h) {
		s.mu.Unlock()
		return nil, nil
	}
	delete(s.lastHealth, h)
	delete(s.loadFailed, h)
	s.timings.Forget(h)
	listeners := append([]func(string){}, s.torrentRemovedListeners...)
	s.mu.Unlock()

	if err := s.db.ForgetInfo(h); err != nil {
		s.log.Warn().Err(err).Str(dlog.KeyHash, h).Msg("forgetting the saved torrent info")
	}
	if err := s.db.ForgetPeers(h); err != nil {
		s.log.Warn().Err(err).Str(dlog.KeyHash, h).Msg("forgetting the torrent's good peers")
	}
	if err := s.db.ForgetUnlisted(h); err != nil {
		s.log.Warn().Err(err).Str(dlog.KeyHash, h).Msg("forgetting which of the torrent's files aren't listed")
	}
	s.forgetAdded(h)
	s.forgetPause(h)
	s.mu.Lock()
	delete(s.peersOffered, h)
	s.mu.Unlock()

	// Remove from client
	var mh metainfo.Hash
	if err := mh.FromHexString(h); err != nil {
		return nil, err
	}

	// a read parked in the torrent would spin once it's dropped, so it goes once they're done
	t, ok := s.c.Torrent(metainfo.NewHashFromHex(h))
	if ok {
		fs.DropWhenIdle(h, t.Drop)
	}
	return listeners, nil
}

// RemoveFromHashOnly removes a torrent by its hash alone, from every route that it's in, stored in
// or being added to. It fails with ErrTorrentNotFound when there's nothing of it to remove. One in
// a route that saves it and in another that streams it leaves only the first, as an app that has
// taken its files from there removes it.
func (s *Service) RemoveFromHashOnly(h string) error {
	return s.removeEverywhere(h, "", removeUnfinished)
}

// RemoveFor is RemoveFromHashOnly for a client that has its torrents in route, or "" if that isn't
// known. In several routes that save it, it leaves only that one, as the others' apps may not have
// taken its files yet. With files, those saved to disk go too, once no other route wants them.
func (s *Service) RemoveFor(route, h string, files bool) error {
	which := removeUnfinished
	if files {
		which = removeAll
	}
	return s.removeEverywhere(h, route, which)
}

// RemoveUnlinked is RemoveFromHashOnly for a torrent whose last link in the mount was deleted. A file
// saved to disk that was hard linked elsewhere, as Radarr and Sonarr do, goes too: that link is the
// one to keep, and with this one left, deleting it wouldn't free any space.
func (s *Service) RemoveUnlinked(h string) error {
	return s.removeEverywhere(h, "", removeLinked)
}

func (s *Service) removeEverywhere(h, asking string, files removal) error {
	routes, err := s.db.RoutesOf(h)
	if err != nil {
		return err
	}
	routes = append(routes, s.s.GetRoutesFromHash(h)...)
	s.adds.Lock()
	for _, p := range s.adding[h] {
		if p.kept && !p.isRemoved() {
			routes = append(routes, p.route)
		}
	}
	s.adds.Unlock()
	if len(routes) == 0 {
		return fmt.Errorf("%w: %s", ErrTorrentNotFound, h)
	}
	saves := s.saveRoutes(routes)
	switch {
	case len(saves) == 0:
	case files == removeLinked:
		// only the stream was deleted: a route's download is left to its app
		routes = slices.DeleteFunc(routes, func(r string) bool { return s.savedFor(r, h) })
	case slices.Contains(saves, asking):
		routes = []string{asking}
	default:
		routes = saves
	}
	slices.Sort(routes)
	var errs []error
	for _, r := range slices.Compact(routes) {
		errs = append(errs, s.removeFromHash(r, h, files))
	}
	return errors.Join(errs...)
}

func (s *Service) AddTorrentFromFile(r, p string) error {
	return s.addTorrentPath(s.startAdd("", r, false), p)
}

func (s *Service) Torrent(h string) (fs.Torrent, bool) {
	var mh metainfo.Hash
	if err := mh.FromHexString(h); err != nil {
		return nil, false
	}
	return s.c.Torrent(mh)
}

func (s *Service) Close() {
	s.StopKeeping()
	s.cancel()
	s.loadWg.Wait()
	s.c.Close()
	s.timings.Close()
}
