package torrent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	dlog "github.com/Apollogeddon/distribyted/internal/log"
)

// torrents/setLocation keeps a torrent for good: its files are downloaded in full and written to
// a folder outside the mount, a few torrents at a time, while the mount goes on streaming it. What's
// written is read back from there, so nothing is downloaded or cached twice. A route with a
// save_folder does so with every torrent added to it, but those it's then told to stream (Stream).

var (
	// ErrSaveFolder is returned for a folder torrents can't be saved to.
	ErrSaveFolder = errors.New("torrents can't be saved there")
	// ErrSaveNotWritable is returned for a folder that can't be written to.
	ErrSaveNotWritable = errors.New("cannot write to directory")
	// ErrSaveMake is returned for a folder that isn't there and can't be made.
	ErrSaveMake = errors.New("cannot make save path")

	// ErrSaveRoute is returned for a torrent that's saved because of the route it's in.
	ErrSaveRoute = errors.New("its route saves every torrent to disk, so remove the torrent instead")

	// ErrSaved is returned for streaming a torrent that someone saved for good.
	ErrSaved = errors.New("the torrent is saved to disk already, and its files stay there")

	errKeepBusy = errors.New("still waiting for the disk; try again shortly")
)

// KeepState is how far saving a torrent to disk has got.
type KeepState int

const (
	// KeepSaving is one being saved, or waiting for its turn or its metadata.
	KeepSaving KeepState = iota
	// KeepFailed is one that stopped, for the reason in Problem.
	KeepFailed
	// KeepDone is one whose files are all there.
	KeepDone
)

// Kept is a torrent saved to disk, or being saved.
type Kept struct {
	Hash, Location string
	// From is where an earlier copy is until this one is finished.
	From    string
	State   KeepState
	Problem string // a short line
	// Waiting is one being saved that waits for others to finish, and Paused one that waits to be resumed.
	Waiting, Paused bool
	// Yielding is one being saved that gets nothing for now, as what someone is watching comes first.
	Yielding bool
	// ByRoute is one saved because its route saves every torrent added to it.
	ByRoute bool
	// Routes are those routes.
	Routes []string
	// ByHand is one that was saved for good (SetLocation).
	ByHand bool
	// Shared is one whose files are wanted by more than a single route that saves, so none of them
	// may take the files away.
	Shared bool
	// Size and Done are the bytes of the files being saved, and of those written.
	Size, Done int64
	// Files is how many bytes are written of each file being saved, by its number.
	Files    map[int]int64
	Finished time.Time
}

// KeepOptions are where torrents can be saved.
type KeepOptions struct {
	// Folders are those that can be written to, with everything beneath them.
	Folders []string
	// Never are folders that can't, even beneath one of Folders: the mount and the metadata.
	Never []string
	// Routes are the folders that routes save every torrent added to them to, by route.
	Routes map[string]string
	// Renamed are the routes that had another name before, by that name.
	Renamed map[string]string
	// Edges is where whole pieces go that files left out share with those saved.
	Edges string
	// Free stands in for asking the system how much of the disk is free, in tests.
	Free func(dir string) (int64, bool)
	// Sync stands in for having a file reach the disk, in tests.
	Sync func(*os.File) error
}

type keeper struct {
	s     *Service
	cache *PieceCache
	opts  KeepOptions
	free  func(dir string) (int64, bool)
	sync  func(*os.File) error
	// playback is whether anything is being watched, and whether any of it is short of data
	playback func() (playing, hungry bool)

	// ops is held while a job is changed from outside its run
	ops sync.Mutex
	// saving is held while records are saved, which must stop before the database closes
	saving sync.Mutex
	closed bool

	// spacing is held while a job makes sure of its space, which the next one then leaves it
	spacing sync.Mutex

	mu    sync.Mutex
	jobs  map[string]*keepJob
	order []string
	// removing are the torrents whose files are being removed, by hash, until that's done
	removing map[string]chan struct{}
	running  map[*keepJob]*keepRunning

	wake   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

type keepRunning struct {
	stop    context.CancelFunc
	stopped chan struct{} // closed once it has
	spaced  bool          // made sure of its space
}

type keepJob struct {
	hash string

	mu       sync.Mutex
	cur, old *diskCopy // old is the finished copy cur replaces
	problem  string
	noRoom   bool       // stopped for want of space, so it can go on once there is some
	roomFrom time.Time  // from when to look for it
	taken    *takenName // stopped as something has one of its names, so it can go on without it
	finished time.Time
	held     bool        // being changed, so it mustn't start
	tried    bool        // had a turn since the start
	yielding atomic.Bool // gets nothing for now, for the sake of what's played
	// owners are the routes it's saved for, and keptByHand for SetLocation. It's nil for one saved
	// before they were recorded, which its folder has to tell.
	owners []string
	// streamed is one that streamed in its route before it was added there again. Links may still show
	// it, so the route's app mustn't take it for a download it can remove.
	streamed bool
	// forGood is one whose files, those that were finished, aren't only a route's: they were saved for
	// good, or it isn't known.
	forGood bool
	// going is one whose files are being removed, so that it streams.
	going bool
}

// keptByHand is the owner of what someone saved for good, whichever routes it's in.
const keptByHand = ""

func (j *keepJob) copy() *diskCopy {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.cur
}

type keepRecord struct {
	Copy     *diskCopyRecord `json:"copy"`
	Old      *diskCopyRecord `json:"old,omitempty"`
	Finished time.Time       `json:"finished,omitzero"`
	Owners   []string        `json:"owners"` // null when they aren't known, as in older records
	Streamed bool            `json:"streamed,omitempty"`
	ForGood  bool            `json:"for_good,omitempty"`
	Going    bool            `json:"going,omitempty"`
}

// KeepCopies lets torrents be saved to disk (SetLocation), and goes on with those that were being
// saved. It must be called before Load, so that the client finds the pieces already there.
func (s *Service) KeepCopies(cache *PieceCache, opts KeepOptions) error {
	ctx, cancel := context.WithCancel(s.ctx)
	k := &keeper{
		s: s, cache: cache, opts: opts, free: freeSpace, sync: (*os.File).Sync, playback: dfs.Playback, jobs: map[string]*keepJob{},
		removing: map[string]chan struct{}{},
		running:  map[*keepJob]*keepRunning{},
		wake:     make(chan struct{}, 1), ctx: ctx, cancel: cancel, done: make(chan struct{}),
	}
	if opts.Free != nil {
		k.free = opts.Free
	}
	if opts.Sync != nil {
		k.sync = opts.Sync
	}
	records, err := s.db.ListKeeps()
	if err != nil {
		cancel()
		return fmt.Errorf("reading what's being saved to disk: %w", err)
	}
	for hash, b := range records {
		var r keepRecord
		if err := json.Unmarshal(b, &r); err != nil || r.Copy == nil || len(hash) != 2*metainfo.HashSize {
			s.log.Error().Err(err).Str(dlog.KeyHash, hash).Msg("a torrent's saved copy can't be made sense of")
			continue
		}
		j := &keepJob{
			hash: hash, cur: k.restore(hash, r.Copy), finished: r.Finished, owners: r.Owners,
			streamed: r.Streamed, forGood: r.ForGood, going: r.Going,
		}
		for i, o := range j.owners {
			j.owners[i] = cmp.Or(opts.Renamed[o], o)
		}
		if r.Old != nil {
			j.old = k.restore(hash, r.Old)
		}
		k.jobs[hash] = j
		k.order = append(k.order, hash)
		if b, ok := s.db.LoadInfo(hash); ok {
			var info metainfo.Info
			if err := bencode.Unmarshal(b, &info); err == nil {
				k.plan(j, &info)
			}
		}
	}
	slices.Sort(k.order)
	s.keeper = k
	for _, hash := range slices.Clone(k.order) {
		if k.jobs[hash].going {
			k.ops.Lock()
			k.removedOrLog(hash, removeAll) // goes on in the background
			k.ops.Unlock()
		}
	}
	go k.work()
	return nil
}

func (k *keeper) newCopy(hash, location string) *diskCopy {
	return &diskCopy{hash: hash, location: location, edges: filepath.Join(k.opts.Edges, hash), open: k.open}
}

func (k *keeper) restore(hash string, r *diskCopyRecord) *diskCopy {
	d := k.newCopy(hash, r.Location)
	d.files, d.dirs, d.have = r.Files, r.Dirs, r.Have
	return d
}

// plan gives a job's copies their layout, and has the mount read the pieces they hold.
func (k *keeper) plan(j *keepJob, info *metainfo.Info) {
	p, err := planCopy(info)
	if err != nil {
		k.fail(j, err)
		return
	}
	j.mu.Lock()
	copies := []*diskCopy{j.cur, j.old}
	j.mu.Unlock()
	for _, d := range copies {
		if d == nil || d.planned() != nil {
			continue
		}
		d.setPlan(p)
		for i := range p.hashes {
			if d.has(i) {
				k.cache.keepPiece(copyPiece{d, i})
			}
		}
	}
}

// allowed is the folder of the configuration that location is in, and its path beneath it.
func (k *keeper) allowed(location string) (folder, rel string, err error) {
	if len(k.opts.Folders) == 0 {
		return "", "", fmt.Errorf("%w: list the folders they may be saved to in torrent.save_folders", ErrSaveFolder)
	}
	if !filepath.IsAbs(location) {
		return "", "", fmt.Errorf("%w: %s isn't an absolute path", ErrSaveFolder, location)
	}
	for _, f := range k.opts.Never {
		if _, in := beneath(f, location); in {
			return "", "", fmt.Errorf("%w: %s is distribyted's own", ErrSaveFolder, location)
		}
	}
	for _, f := range k.opts.Folders {
		if rel, in := beneath(f, location); in {
			return filepath.Clean(f), rel, nil
		}
	}
	return "", "", fmt.Errorf("%w: %s isn't in any folder of torrent.save_folders", ErrSaveFolder, location)
}

func beneath(folder, p string) (rel string, in bool) {
	if folder == "" {
		return "", false
	}
	rel, err := filepath.Rel(folder, p)
	return rel, err == nil && filepath.IsLocal(rel)
}

// open opens a location so that nothing outside its folder can be reached through it, whatever a
// torrent's names or the links on the disk say.
func (k *keeper) open(location string) (*os.Root, error) {
	folder, rel, err := k.allowed(location)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(folder)
	if err != nil || rel == "." {
		return root, err
	}
	defer root.Close()
	return root.OpenRoot(rel)
}

// ready makes a location if it isn't there, and checks that it can be written to. A folder of the
// configuration itself isn't made: when it's missing, its disk most likely isn't mounted.
func (k *keeper) ready(location string) error {
	folder, rel, err := k.allowed(location)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSaveMake, err)
	}
	defer root.Close()
	if err := root.MkdirAll(rel, 0o777); err != nil && rel != "." {
		return fmt.Errorf("%w: %w", ErrSaveMake, err)
	}
	dir, err := root.OpenRoot(rel)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSaveMake, err)
	}
	defer dir.Close()
	name := fmt.Sprintf(".distribyted-%x.tmp", rand.Uint64()) //nolint:gosec // only has to be unused
	f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil && !isDiskFull(err) {
		return fmt.Errorf("%w: %w", ErrSaveNotWritable, err)
	}
	if err == nil {
		_ = f.Close()
		_ = dir.Remove(name)
	}
	return nil
}

// SetLocation saves the torrents' files to location for good, or with one saved already, moves it
// there. Those not here are left out, and "all" on its own is every torrent.
func (s *Service) SetLocation(hashes []string, location string) error {
	k := s.keeper
	if k == nil {
		return fmt.Errorf("%w: saving isn't set up", ErrSaveFolder)
	}
	if filepath.IsAbs(location) {
		location = filepath.Clean(location)
	}
	if err := k.ready(location); err != nil {
		return err
	}
	here := s.s.GetAllTorrents()
	if len(hashes) == 1 && hashes[0] == "all" {
		hashes = hashes[:0:0]
		for h := range here {
			hashes = append(hashes, h)
		}
		slices.Sort(hashes)
	}
	var errs []error
	for _, h := range hashes {
		if here[h] != nil {
			errs = append(errs, k.keep(h, keepFor{location: location, owner: keptByHand}))
		}
	}
	return errors.Join(errs...)
}

// saveRoutes are those of routes that save their torrents to disk.
func (s *Service) saveRoutes(routes []string) []string {
	if s.keeper == nil {
		return nil
	}
	var out []string
	for _, r := range routes {
		if s.keeper.opts.Routes[r] != "" {
			out = append(out, r)
		}
	}
	return out
}

// checkSaves refuses a torrent for a route that saves to a folder it can't: it mustn't be streamed
// instead.
func (s *Service) checkSaves(route string) error {
	if len(s.saveRoutes([]string{route})) == 0 {
		return nil
	}
	return s.keeper.ready(s.keeper.opts.Routes[route])
}

// saveInRoute has a torrent that's being added to a route saved to disk, if that's what the route
// does. It's never called for those a start loads: those that streamed go on streaming, and files
// that an app has moved away stay away. One that's saved already is shared, wherever it is: moving
// it would take it from where someone wants it.
func (s *Service) saveInRoute(p *pendingAdd, hash string) error {
	if len(s.saveRoutes([]string{p.route})) == 0 {
		return nil
	}
	streamed := s.streamsIn(p, hash) && !s.savedFor(p.route, hash)
	return s.keeper.keep(hash, keepFor{
		location: s.keeper.opts.Routes[p.route], owner: p.route, streamed: streamed, unless: p.stream.Load,
	})
}

// streamsIn reports whether a torrent is in the route p adds it to already, or will be once it has loaded.
func (s *Service) streamsIn(p *pendingAdd, hash string) bool {
	if slices.Contains(s.s.GetRoutesFromHash(hash), p.route) {
		return true
	}
	s.adds.Lock()
	defer s.adds.Unlock()
	return s.s.addedKnown(hash) && slices.ContainsFunc(s.adding[hash], func(o *pendingAdd) bool {
		return o != p && o.route == p.route && !o.isRemoved()
	})
}

// savedByRoute reports whether a torrent is saved by a route it's in.
func (s *Service) savedByRoute(hash string) bool {
	return slices.ContainsFunc(s.s.GetRoutesFromHash(hash), func(r string) bool { return s.savedFor(r, hash) })
}

// savedFor reports whether a torrent is being saved, or was, for a route.
func (s *Service) savedFor(route, hash string) bool {
	if len(s.saveRoutes([]string{route})) == 0 {
		return false
	}
	k := s.keeper
	k.mu.Lock()
	j := k.jobs[hash]
	k.mu.Unlock()
	return j != nil && k.owns(j, route)
}

// owns reports whether a job saves its torrent for a route.
func (k *keeper) owns(j *keepJob, route string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.owners == nil {
		return j.cur.location == k.opts.Routes[route]
	}
	return slices.Contains(j.owners, route)
}

// Stream has a torrent stream that route saves, or any route with "", as if it didn't. The files written
// for it go, unless another route wants them. One that's still being added is remembered. It fails with
// ErrSaved for one that was saved for good.
func (s *Service) Stream(hash, route string) error {
	s.adds.Lock()
	for _, p := range s.adding[hash] {
		if route == "" || p.route == route {
			p.stream.Store(true)
		}
	}
	s.adds.Unlock()
	if s.keeper == nil {
		return nil
	}
	if k, ok := s.Keeps()[hash]; ok && k.State == KeepDone {
		s.s.settled(hash) // an app has seen it complete, and may be importing it
	}
	// an add that began to save it before it was told is seen here
	return s.keeper.stream(hash, route, func() []string { return s.routesOf(hash) })
}

// RoutesOf are the routes a torrent is in, or being added to.
func (s *Service) RoutesOf(hash string) []string { return s.routesOf(hash) }

func (k *keeper) stream(hash, route string, in func() []string) error {
	defer k.awaitRemoval(hash)
	k.ops.Lock()
	defer k.ops.Unlock()
	j, err := k.hold(hash)
	if err != nil || j == nil {
		return err
	}
	defer k.release(j)
	k.knowOwners(j)
	j.mu.Lock()
	finished, forGood := !j.finished.IsZero(), j.forGood
	j.mu.Unlock()
	if finished && (forGood || j.byHand()) {
		return ErrSaved
	}
	if forGood {
		k.giveUp(j)
		return nil
	}
	left := in()
	j.mu.Lock()
	j.owners = slices.DeleteFunc(slices.Clone(j.owners), func(o string) bool { return o == keptByHand })
	j.mu.Unlock()
	if route != "" && k.wantedBy(j, route, left) {
		k.save(j)
		return nil
	}
	// first, or after a crash with only some of the files gone it would be a finished download
	j.mu.Lock()
	j.going = true
	j.mu.Unlock()
	k.save(j)
	return k.removed(hash, removeAll)
}

// RetryKeep goes on saving a torrent that stopped.
func (s *Service) RetryKeep(hash string) error {
	return s.changeKeep(hash, func(k *keeper, j *keepJob) {
		j.setProblem("")
		k.save(j)
	})
}

// StopKeep gives up saving a torrent that isn't finished, and removes what was written since it
// last was.
func (s *Service) StopKeep(hash string) error {
	if s.savedByRoute(hash) {
		return ErrSaveRoute
	}
	return s.changeKeep(hash, (*keeper).giveUp)
}

// giveUp takes a held job back to what it last finished, or drops it if it never did.
func (k *keeper) giveUp(j *keepJob) {
	j.mu.Lock()
	old, finished := j.old, !j.finished.IsZero()
	j.mu.Unlock()
	if finished {
		return
	}
	if old == nil && k.trim(j) {
		j.mu.Lock()
		j.problem, j.finished = "", time.Now()
		j.mu.Unlock()
		k.save(j)
		return
	}
	k.discard(j)
	if old == nil {
		k.drop(j)
		return
	}
	j.mu.Lock()
	j.cur, j.old, j.problem, j.finished = old, nil, "", time.Now()
	j.mu.Unlock()
	k.save(j)
}

func (s *Service) changeKeep(hash string, change func(*keeper, *keepJob)) error {
	k := s.keeper
	if k == nil {
		return ErrTorrentNotFound
	}
	k.ops.Lock()
	defer k.ops.Unlock()
	j, err := k.hold(hash)
	if err != nil {
		return err
	}
	if j == nil {
		return ErrTorrentNotFound
	}
	defer k.release(j)
	change(k, j)
	return nil
}

// Keeps are the torrents saved to disk, or being saved, by hash.
func (s *Service) Keeps() map[string]Kept {
	out := map[string]Kept{}
	k := s.keeper
	if k == nil {
		return out
	}
	k.mu.Lock()
	jobs := make([]*keepJob, 0, len(k.jobs))
	running := map[*keepJob]bool{}
	for _, j := range k.jobs {
		jobs = append(jobs, j)
		running[j] = k.running[j] != nil
	}
	k.mu.Unlock()
	for _, j := range jobs {
		v := j.kept()
		v.Paused = v.State != KeepDone && s.s.Paused(j.hash)
		v.Waiting = v.State == KeepSaving && !running[j] && !v.Paused
		v.Yielding = v.State == KeepSaving && running[j] && !v.Paused && j.yielding.Load()
		v.Routes = slices.DeleteFunc(s.s.GetRoutesFromHash(j.hash), func(r string) bool { return !s.savedFor(r, j.hash) })
		v.ByRoute = len(v.Routes) > 0
		v.ByHand = j.byHand() || !v.ByRoute && j.legacy()
		v.Shared = len(v.Routes) > 1 || j.byHand() || j.wasStreamed() || j.copy().adopted()
		out[j.hash] = v
	}
	return out
}

func (j *keepJob) byHand() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Contains(j.owners, keptByHand)
}

func (j *keepJob) wasStreamed() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.streamed
}

func (j *keepJob) kept() Kept {
	j.mu.Lock()
	cur, old := j.cur, j.old
	v := Kept{Hash: j.hash, Location: cur.location, Problem: j.problem, Finished: j.finished, Files: map[int]int64{}}
	j.mu.Unlock()
	if old != nil {
		v.From = old.location
	}
	switch {
	case !v.Finished.IsZero():
		v.State = KeepDone
	case v.Problem != "":
		v.State = KeepFailed
	}
	if p := cur.planned(); p != nil {
		for _, i := range cur.numbers() {
			v.Files[i] = cur.written(i)
			if f, _ := cur.file(i); f.Stage != stageDone && v.Files[i] > 0 {
				// not before it's been read back and has its name, which with all of it written can take a while
				v.Files[i] = min(v.Files[i], p.files[i].length-1)
			}
			v.Size += p.files[i].length
			v.Done += v.Files[i]
		}
	}
	return v
}

func (j *keepJob) setProblem(p string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.problem, j.noRoom, j.taken = p, false, nil
}

// hold stops a job, if it runs, and keeps it stopped until release. ops must be held.
func (k *keeper) hold(hash string) (*keepJob, error) {
	k.mu.Lock()
	j := k.jobs[hash]
	if j == nil {
		k.mu.Unlock()
		return nil, nil
	}
	j.mu.Lock()
	j.held = true
	j.mu.Unlock()
	var stopped chan struct{}
	if r := k.running[j]; r != nil {
		r.stop()
		stopped = r.stopped
	}
	k.mu.Unlock()
	if stopped != nil {
		select {
		case <-stopped:
		case <-time.After(15 * time.Second): // a disk that doesn't answer
			k.release(j)
			return nil, errKeepBusy
		}
	}
	return j, nil
}

func (k *keeper) release(j *keepJob) {
	j.mu.Lock()
	j.held = false
	j.mu.Unlock()
	k.nudge()
}

func (k *keeper) nudge() {
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// keepFor is where to save a torrent, and for whom.
type keepFor struct {
	location, owner string
	streamed        bool
	unless          func() bool // asked last, for one that's to be streamed after all
}

// keep saves a torrent. One that's saved already only moves for someone who asked for that, not for a
// route.
func (k *keeper) keep(hash string, to keepFor) error {
	location := to.location
	if !k.awaitRemoval(hash) {
		return errKeepBusy
	}
	k.ops.Lock()
	defer k.ops.Unlock()
	k.mu.Lock()
	removing := k.removing[hash] != nil
	k.mu.Unlock()
	if removing {
		return errKeepBusy
	}
	if to.unless != nil && to.unless() {
		return nil
	}
	j, err := k.hold(hash)
	if err != nil {
		return err
	}
	if j == nil {
		j = &keepJob{hash: hash, cur: k.newCopy(hash, location), held: true, owners: []string{to.owner}, streamed: to.streamed}
		k.save(j)
		k.mu.Lock()
		k.jobs[hash] = j
		k.order = append(k.order, hash)
		k.mu.Unlock()
		k.release(j)
		return nil
	}
	defer k.release(j)

	k.knowOwners(j)
	j.mu.Lock()
	if !slices.Contains(j.owners, to.owner) {
		j.owners = append(slices.Clone(j.owners), to.owner)
	}
	j.streamed = j.streamed || to.streamed
	cur, old, finished := j.cur, j.old, !j.finished.IsZero()
	j.forGood = j.forGood || to.owner == keptByHand && finished && cur.location == location
	j.mu.Unlock()
	if to.owner != keptByHand {
		location = cur.location
	}
	switch {
	case cur.location == location && finished:
		if !k.forgetMissing(cur) {
			k.save(j)
			return nil
		}
	case cur.location == location: // tried again
	case finished, old == nil && k.trim(j):
		old, cur = cur, k.newCopy(hash, location)
	default:
		k.discard(j)
		cur = k.newCopy(hash, location)
		if old != nil && old.location == location {
			cur, old = old, nil
		}
	}
	j.mu.Lock()
	j.cur, j.old, j.problem, j.finished = cur, old, "", time.Time{}
	j.mu.Unlock()
	k.save(j)
	return nil
}

// knowOwners settles who a job from before that was kept is for.
func (k *keeper) knowOwners(j *keepJob) {
	var before []string
	for _, r := range k.s.s.GetRoutesFromHash(j.hash) {
		if k.opts.Routes[r] != "" && k.owns(j, r) {
			before = append(before, r)
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.owners == nil {
		j.forGood = !j.finished.IsZero() || j.old != nil || j.cur.keptAny()
		j.owners = before
		if len(before) == 0 {
			j.owners = []string{keptByHand}
		}
	}
}

// routeLeft forgets a torrent that a route no longer has, with the files written for it that which
// says, unless what else has it wants them. in tells which routes have it.
func (k *keeper) routeLeft(hash, route string, in func() []string, which removal) {
	defer k.awaitRemoval(hash)
	k.ops.Lock()
	defer k.ops.Unlock()
	left := in()
	k.mu.Lock()
	j := k.jobs[hash]
	k.mu.Unlock()
	if j == nil || slices.Contains(left, route) {
		return
	}
	if len(left) > 0 && k.wantedBy(j, route, left) {
		k.save(j)
		return
	}
	k.removedOrLog(hash, which)
}

// wantedBy takes a route from a job's owners, and reports whether any is among those left.
func (k *keeper) wantedBy(j *keepJob, route string, left []string) bool {
	if j.legacy() {
		saves := slices.ContainsFunc(left, func(r string) bool { return k.opts.Routes[r] != "" })
		return saves || k.opts.Routes[route] == "" || !k.owns(j, route)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	owned := func(r string) bool { return slices.Contains(j.owners, r) }
	switch {
	case owned(route):
		j.owners = slices.DeleteFunc(slices.Clone(j.owners), func(o string) bool { return o == route })
	case !slices.ContainsFunc(left, func(r string) bool { return !owned(r) }):
		// what was saved by hand went with the last route that isn't one of those it's saved for
		j.owners = slices.DeleteFunc(slices.Clone(j.owners), func(o string) bool { return o == keptByHand })
	}
	return owned(keptByHand) || slices.ContainsFunc(left, owned)
}

func (j *keepJob) legacy() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.owners == nil
}

// trim takes a job's copy back to the files it was once finished with, if it was.
func (k *keeper) trim(j *keepJob) bool {
	d := j.copy()
	was, err := d.trim()
	if err != nil {
		k.s.log.Warn().Err(err).Str(dlog.KeyHash, j.hash).Msg("removing the unfinished files of a copy")
	}
	if was && d.planned() != nil {
		d.forgetUnheld()
	}
	return was
}

// discard removes the copy a job is making.
func (k *keeper) discard(j *keepJob) {
	d := j.copy()
	k.cache.dropKept(func(o *diskCopy) bool { return o == d })
	if err := d.remove(removeAll); err != nil {
		k.s.log.Warn().Err(err).Str(dlog.KeyHash, j.hash).Msg("removing an unfinished copy")
	}
}

// drop forgets a job, leaving its files as they are.
func (k *keeper) drop(j *keepJob) {
	k.detach(j)
	k.forget(j)
}

func (k *keeper) detach(j *keepJob) {
	k.mu.Lock()
	delete(k.jobs, j.hash)
	k.order = slices.DeleteFunc(k.order, func(h string) bool { return h == j.hash })
	k.mu.Unlock()
	k.cache.dropKept(func(d *diskCopy) bool { return d.hash == j.hash })
}

func (k *keeper) forget(j *keepJob) {
	if err := os.RemoveAll(filepath.Join(k.opts.Edges, j.hash)); err != nil {
		k.s.log.Warn().Err(err).Str(dlog.KeyHash, j.hash).Msg("removing a copy's edge pieces")
	}
	k.saving.Lock()
	defer k.saving.Unlock()
	if k.closed {
		return
	}
	if err := k.s.db.ForgetKeep(j.hash); err != nil {
		k.s.log.Warn().Err(err).Str(dlog.KeyHash, j.hash).Msg("forgetting a copy")
	}
}

// forgetMissing has a finished copy's files that are no longer there written again, and reports
// whether there are any. One changed since is left, as it may be someone's.
func (k *keeper) forgetMissing(d *diskCopy) bool {
	root, err := d.open(d.location)
	if err != nil {
		return false
	}
	defer root.Close()
	missing := false
	for _, i := range d.numbers() {
		f, _ := d.file(i)
		if _, err := root.Lstat(local(f.Path)); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		missing = true
		d.setFile(i, copyFile{Path: f.Path})
		if p := d.planned(); p != nil {
			d.forgetPieces(i)
		}
	}
	return missing
}

func (d *diskCopy) forgetPieces(file int) {
	begin, end := d.planned().pieces(file)
	for i := begin; i < end; i++ {
		d.setHas(i, false)
	}
}

// forgetUnheld forgets the pieces that no file of the copy holds any longer.
func (d *diskCopy) forgetUnheld() {
	for i := range d.planned().hashes {
		if !d.holds(i) {
			d.setHas(i, false)
		}
	}
}

// torrentRemoved forgets a torrent that's gone, with the files written for it that which says.
func (k *keeper) torrentRemoved(hash string, which removal) {
	defer k.awaitRemoval(hash)
	k.ops.Lock()
	defer k.ops.Unlock()
	k.removedOrLog(hash, which)
}

func (k *keeper) removedOrLog(hash string, which removal) {
	if err := k.removed(hash, which); err != nil {
		k.s.log.Error().Err(err).Str(dlog.KeyHash, hash).Msg("a removed torrent's unfinished files stay on the disk")
	}
}

// awaitRemoval waits for a torrent's files to be removed, if they are being, and reports whether they
// were in time. ops mustn't be held, as a disk that doesn't answer isn't the other torrents' problem.
func (k *keeper) awaitRemoval(hash string) bool {
	k.mu.Lock()
	done := k.removing[hash]
	k.mu.Unlock()
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(diskWait):
		return false
	}
}

// removed forgets a copy, then removes its files in the background: nothing is told of them any longer
// by then. ops must be held.
func (k *keeper) removed(hash string, which removal) error {
	j, err := k.hold(hash)
	if err != nil || j == nil {
		return err
	}
	k.detach(j)
	done := make(chan struct{})
	k.mu.Lock()
	k.removing[hash] = done
	k.mu.Unlock()
	go func() {
		j.mu.Lock()
		copies := []*diskCopy{j.cur, j.old}
		j.mu.Unlock()
		for _, d := range copies {
			if d == nil {
				continue
			}
			if err := d.remove(which); err != nil {
				k.s.log.Warn().Err(err).Str(dlog.KeyHash, hash).Str("location", d.location).Msg("removing a torrent's files from the disk")
			}
		}
		k.forget(j) // after the files, or a crash in between would leave them nobody's
		k.mu.Lock()
		delete(k.removing, hash)
		k.mu.Unlock()
		close(done)
	}()
	return nil
}

// filesChosen goes on with a finished copy when a file it hasn't got was chosen since, and starts
// an unfinished one again with the files now chosen.
func (k *keeper) filesChosen(hash string) {
	k.ops.Lock()
	defer k.ops.Unlock()
	j, err := k.hold(hash)
	if err != nil || j == nil {
		return
	}
	defer k.release(j)
	wanted, err := k.wanted(hash)
	if err != nil {
		return
	}
	cur := j.copy()
	p := cur.planned()
	if p == nil || !slices.ContainsFunc(wanted, func(i int) bool {
		_, ok := cur.file(i)
		return !ok && i < len(p.files) && !p.files[i].pad
	}) {
		return
	}
	j.mu.Lock()
	j.finished = time.Time{}
	j.mu.Unlock()
	k.save(j) // its turn may only come after a restart
}

// wanted are the numbers of the torrent's files that weren't left out (torrents/filePrio).
func (k *keeper) wanted(hash string) ([]int, error) {
	files, err := k.s.Files(hash)
	if err != nil {
		return nil, err
	}
	var out []int
	for i, f := range files {
		if f.Listed {
			out = append(out, i)
		}
	}
	return out, nil
}

func (k *keeper) save(j *keepJob) {
	// from before it's read, so that an older one is never saved over it
	k.saving.Lock()
	defer k.saving.Unlock()
	if k.closed {
		return
	}
	j.mu.Lock()
	r := keepRecord{Copy: j.cur.record(), Finished: j.finished, Owners: j.owners, Streamed: j.streamed, ForGood: j.forGood, Going: j.going}
	if j.old != nil {
		r.Old = j.old.record()
	}
	j.mu.Unlock()
	b, err := json.Marshal(r)
	if err == nil {
		err = k.s.db.SaveKeep(j.hash, b)
	}
	if err != nil {
		k.s.log.Error().Err(err).Str(dlog.KeyHash, j.hash).Msg("saving how far a copy has got")
	}
}

func (k *keeper) fail(j *keepJob, err error) {
	j.mu.Lock()
	j.problem, j.noRoom, j.roomFrom = shortProblem(err), errors.Is(err, errNoRoom), time.Time{}
	j.taken = nil
	_ = errors.As(err, &j.taken)
	if isDiskFull(err) {
		// the disk said so itself, for all that free may say, as with a quota: no use in asking at once
		j.noRoom, j.roomFrom = true, time.Now().Add(keepFullWait)
	}
	j.mu.Unlock()
	k.s.log.Error().Err(err).Str(dlog.KeyHash, j.hash).Str("location", j.copy().location).
		Msg("saving a torrent to disk stopped: " + shortProblem(err))
}

// goOn goes on with jobs that stopped for something that's no longer so, as a download client has
// nobody to ask again: the first that wanted for space and now has it, one at a time, so that each
// leaves its space to the next, and those whose names are free.
func (k *keeper) goOn() {
	k.mu.Lock()
	jobs := make([]*keepJob, 0, len(k.order))
	for _, h := range k.order {
		if j := k.jobs[h]; k.running[j] == nil {
			jobs = append(jobs, j)
		}
	}
	k.mu.Unlock()
	for _, j := range jobs {
		j.mu.Lock()
		stopped, d, taken := j.problem != "" && !j.held, j.cur, j.taken
		noRoom := j.noRoom && time.Now().After(j.roomFrom)
		j.mu.Unlock()
		if stopped && taken != nil && k.nameFree(d, taken) {
			k.s.log.Info().Str(dlog.KeyHash, j.hash).Str("location", d.location).Msg("the name is free again; saving goes on")
			j.setProblem("")
			k.nudge()
			continue
		}
		if !stopped || !noRoom {
			continue
		}
		if have, ok := k.free(d.location); !ok || have-k.spoken(j) < d.unwritten()+k.limits().SpaceLeft {
			continue
		}
		k.s.log.Info().Str(dlog.KeyHash, j.hash).Str("location", d.location).Msg("there's space again; saving goes on")
		j.setProblem("")
		k.nudge()
		return
	}
}

// nameFree reports whether what had a name of a copy no longer does, or if that was another copy,
// whether it's still that one's.
func (k *keeper) nameFree(d *diskCopy, taken *takenName) bool {
	if taken.other && !k.others(d, taken.name) {
		return true
	}
	root, err := d.open(d.location)
	if err != nil {
		return false
	}
	defer root.Close()
	_, err = root.Lstat(local(taken.name))
	return errors.Is(err, fs.ErrNotExist)
}

// others reports whether a file of d's folder is one that another torrent's copy has, or will.
func (k *keeper) others(d *diskCopy, name string) bool {
	k.mu.Lock()
	jobs := slices.Collect(maps.Values(k.jobs))
	k.mu.Unlock()
	at := filepath.Join(d.location, local(name))
	for _, j := range jobs {
		j.mu.Lock()
		copies := []*diskCopy{j.cur, j.old}
		j.mu.Unlock()
		for _, o := range copies {
			if o == nil || o.hash == d.hash {
				continue
			}
			if rel, in := beneath(o.location, at); in && o.finished(filepath.ToSlash(rel)) {
				return true
			}
		}
	}
	return false
}

// next is the first job that can go on: those that had no turn yet come first, as nobody may have any
// of the others, however many they are, and then those whose turn was longest ago.
func (k *keeper) next() (*keepJob, dfs.Torrent) {
	k.mu.Lock()
	jobs := make([]*keepJob, 0, len(k.order))
	for _, h := range k.order {
		if j := k.jobs[h]; k.running[j] == nil {
			jobs = append(jobs, j)
		}
	}
	k.mu.Unlock()
	here := k.s.s.GetAllTorrents()
	var again *keepJob
	for _, j := range jobs {
		t := here[j.hash]
		if t == nil || t.Info() == nil {
			continue
		}
		if j.copy().planned() == nil && j.runnable(true) {
			k.plan(j, t.Info())
		}
		if !k.canRun(j) {
			continue
		}
		if !j.hadTurn() {
			return j, t
		}
		if again == nil {
			again = j
		}
	}
	if again == nil {
		return nil, nil
	}
	return again, here[again.hash]
}

func (j *keepJob) hadTurn() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.tried
}

// runnable reports whether a job can go on. With layout, a finished one counts too, which still
// needs its layout for the mount to read from it.
func (j *keepJob) runnable(layout bool) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return !j.held && j.problem == "" && (layout || j.finished.IsZero())
}

// canRun reports whether a job can go on now.
func (k *keeper) canRun(j *keepJob) bool { return j.runnable(false) && !k.s.s.Paused(j.hash) }

// othersWait reports whether a job waits that could go on.
func (k *keeper) othersWait() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.running) < k.limits().AtOnce {
		return false
	}
	for _, o := range k.jobs {
		if k.running[o] == nil && k.canRun(o) {
			return true
		}
	}
	return false
}

// spoken is how much of the disk the jobs running beside j still have to write. Those on other disks
// count too, as which disk a folder is on can't be told everywhere.
func (k *keeper) spoken(j *keepJob) int64 {
	k.mu.Lock()
	defer k.mu.Unlock()
	var n int64
	for o, r := range k.running {
		if o != j && r.spaced {
			n += o.copy().unwritten()
		}
	}
	return n
}

func (k *keeper) setSpaced(j *keepJob) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if r := k.running[j]; r != nil {
		r.spaced = true
	}
}

func (k *keeper) work() {
	defer close(k.done)
	k.checkFinished()
	var looking atomic.Bool
	var runs sync.WaitGroup
	defer runs.Wait()
	var roomAt time.Time
	for k.ctx.Err() == nil {
		if time.Since(roomAt) > keepRoomEvery {
			// on its own, as the disk of any of them may not answer
			if looking.CompareAndSwap(false, true) {
				go func() {
					defer looking.Store(false)
					k.goOn()
				}()
			}
			roomAt = time.Now()
		}
		var j *keepJob
		var t dfs.Torrent
		k.mu.Lock()
		full := len(k.running) >= k.limits().AtOnce
		k.mu.Unlock()
		if !full {
			j, t = k.next()
		}
		if j == nil {
			select {
			case <-k.ctx.Done():
			case <-k.wake:
			case <-time.After(2 * time.Second): // a torrent may have loaded, or got its metadata
			}
			continue
		}
		ctx, cancel := context.WithCancel(k.ctx)
		r := &keepRunning{stop: cancel, stopped: make(chan struct{})}
		k.mu.Lock()
		// held since it was picked
		start := k.canRun(j) && k.jobs[j.hash] == j && j.copy().planned() != nil
		if start {
			k.running[j] = r
		}
		k.mu.Unlock()
		if !start {
			cancel()
			continue
		}
		j.mu.Lock()
		j.tried = true
		j.mu.Unlock()
		runs.Go(func() {
			if err := k.run(ctx, j, t); err != nil && ctx.Err() == nil && !errors.Is(err, errKeepTurn) {
				k.fail(j, err)
			}
			k.mu.Lock()
			delete(k.running, j)
			// the others go first next time
			if i := slices.Index(k.order, j.hash); i >= 0 {
				k.order = append(slices.Delete(k.order, i, i+1), j.hash)
			}
			k.mu.Unlock()
			cancel()
			close(r.stopped)
			k.nudge()
		})
	}
}

// checkFinished finds the finished copies' files that were moved, removed or changed while
// distribyted wasn't running, so that the mount doesn't count on them. It does so in the background,
// each of the configuration's folders apart from the others, as one's disk may not answer.
func (k *keeper) checkFinished() {
	k.mu.Lock()
	jobs := slices.Collect(maps.Values(k.jobs))
	k.mu.Unlock()
	type jobCopy struct {
		j *keepJob
		d *diskCopy
	}
	copies := map[string][]jobCopy{}
	for _, j := range jobs {
		j.mu.Lock()
		for _, d := range []*diskCopy{j.cur, j.old} {
			if d == nil || d.planned() == nil {
				continue
			}
			folder, _, _ := k.allowed(d.location)
			copies[folder] = append(copies[folder], jobCopy{j, d})
		}
		j.mu.Unlock()
	}
	for _, cs := range copies {
		go func() {
			for _, c := range cs {
				if k.ctx.Err() != nil {
					return
				}
				if c.d.checkFinished() {
					k.save(c.j)
				}
			}
		}()
	}
}

// noteInode notes the inode of a file from before they were kept, while it's sure to be that file.
func (d *diskCopy) noteInode(i int, file *os.File) (noted bool) {
	fi, err := file.Stat()
	if err != nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if f := d.files[i]; f != nil && f.Stage == stageDone && f.Inode == 0 && f.is(fi) {
		f.Inode = inode(fi)
		return f.Inode != 0
	}
	return false
}

// checkFinished reports whether it learned something of them to save.
func (d *diskCopy) checkFinished() (learned bool) {
	root, err := d.open(d.location)
	if err == nil {
		defer root.Close()
	}
	for _, i := range d.numbers() {
		if f, _ := d.file(i); f.Stage != stageDone {
			continue
		}
		if err == nil {
			if f, _, ferr := d.openFile(root, i); ferr == nil {
				learned = d.noteInode(i, f) || learned
				_ = f.Close()
				continue
			}
		}
		begin, end := d.planned().pieces(i)
		for p := begin; p < end; p++ {
			copyPiece{d, p}.Distrust()
		}
	}
	return learned
}

// StopKeeping stops saving torrents, to go on at the next start. It must come before the
// database closes.
func (s *Service) StopKeeping() {
	k := s.keeper
	if k == nil {
		return
	}
	k.cancel()
	select {
	case <-k.done:
	case <-time.After(10 * time.Second):
		s.log.Warn().Msg("the disk torrents are saved to isn't answering; stopping without it")
	}
	k.saving.Lock()
	defer k.saving.Unlock()
	k.closed = true
}
