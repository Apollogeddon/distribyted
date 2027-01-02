package torrent

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // what BitTorrent names its pieces by
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/dustin/go-humanize"

	dfs "github.com/Apollogeddon/distribyted/internal/fs"
	dlog "github.com/Apollogeddon/distribyted/internal/log"
)

const (
	keepTick = 100 * time.Millisecond
	// keepWindow is how much is asked for at a time with nobody watching. The client has no
	// limit of its own for a torrent, or for how much of the line one takes, so holding back is
	// asking for less.
	keepWindow = 64 << 20
	// keepWindowPieces bounds that for torrents with small pieces.
	keepWindowPieces = 128
	// keepBackOff is how long nothing is asked for after someone watching ran short.
	keepBackOff = 2 * time.Second
	// yieldingAfter is how long one that holds back gets nothing before the pages say so.
	yieldingAfter = 10 * time.Second
	// keepSaveEvery is how much of the work a crash can lose. Each time adds the whole record to the
	// database, which only gives the space back later.
	keepSaveEvery = 30 * time.Second
	// keepSweepEvery is how often the cache is looked through for pieces still to be written,
	// before it evicts them.
	keepSweepEvery = 500 * time.Millisecond
	// keepStall is how long one that gets nothing goes before another has its turn. Holding back for
	// someone watching doesn't count: any other would have to as well.
	keepStall = 5 * time.Minute
	// keepStallAlone is that for one with nobody to get it from.
	keepStallAlone = time.Minute
	// keepRoomEvery is how often to look whether there's space again for those that ran out.
	keepRoomEvery = 10 * time.Second
	// keepFullWait is how long to wait when a write failed for want of space, however much there seems
	// to be.
	keepFullWait = time.Minute
	// keepChecks is how often a piece can read back wrong before the disk is given up on.
	keepChecks = 3
)

// pieceTorrent is what saving a torrent needs of the client's.
type pieceTorrent interface {
	PieceState(int) torrent.PieceState
	Piece(int) torrent.Piece
	DownloadPieces(begin, end int)
	CancelPieces(begin, end int)
}

var _ pieceTorrent = TorrentWrapper{}

// askedPiece is a piece asked of the client.
type askedPiece struct {
	// aside is whether it completes outside the cache. One that someone else had asked for
	// already goes where it would have.
	aside bool
	mine  bool // asked for here, so here to cancel
}

// errKeepTurn ends a run that gets nothing, for another to have its turn.
var errKeepTurn = errors.New("getting nothing")

// errNoRoom is one that stopped for want of space.
var errNoRoom = errors.New("no room on the disk")

type copyRun struct {
	k    *keeper
	j    *keepJob
	d    *diskCopy
	t    dfs.Torrent
	pt   pieceTorrent
	plan *copyPlan
	root *os.Root

	parts  map[int]*os.File
	todo   []int
	asked  map[int]askedPiece
	hashes map[string]bool // of the pieces asked for: some torrents repeat one
	buf    []byte

	unsynced   []int // written since the disk last took everything
	peersKnown bool  // whether those that send it are saved already

	hungryAt, savedAt, sweptAt, progressAt time.Time
	wroteAt                                time.Time // when a piece was last written, in this run
	playing                                bool
	gaveWay                                bool // nothing is asked for while anything is played (KeepLimits.StreamsFirst)
}

func (k *keeper) run(ctx context.Context, j *keepJob, t dfs.Torrent) error {
	pt, ok := t.(pieceTorrent)
	if !ok {
		return problemf(nil, "This torrent can't be saved")
	}
	d := j.copy()
	r := &copyRun{
		k: k, j: j, d: d, t: t, pt: pt, plan: d.planned(),
		parts: map[int]*os.File{}, asked: map[int]askedPiece{}, hashes: map[string]bool{},
	}
	r.buf = make([]byte, r.plan.pieceLen)
	defer r.close()
	k.s.log.Info().Str(dlog.KeyHash, j.hash).Str(dlog.KeyName, t.Name()).Str("location", d.location).Msg("saving a torrent to disk")

	if err := k.ready(d.location); err != nil {
		return problemf(err, "%s", readyProblem(err))
	}
	var err error
	if r.root, err = k.open(d.location); err != nil {
		return err
	}
	if err := r.chooseFiles(); err != nil {
		return err
	}
	for range keepChecks {
		if err := r.adopt(ctx); err != nil {
			return err
		}
		if err := r.openParts(); err != nil {
			return err
		}
		if err := r.fetch(ctx); err != nil {
			return err
		}
		wrong, err := r.check(ctx)
		if err != nil {
			return err
		}
		if wrong == 0 {
			return r.finish()
		}
		k.s.log.Warn().Str(dlog.KeyHash, j.hash).Int("pieces", wrong).Msg("the disk gave back something other than was written; writing it again")
	}
	return problemf(nil, "The disk doesn't give back what's written to it")
}

func readyProblem(err error) string {
	switch {
	case errors.Is(err, ErrSaveFolder):
		return "That folder isn't in save_folders"
	case errors.Is(err, ErrSaveNotWritable):
		return "Can't write to the folder"
	}
	return "The folder isn't there"
}

// chooseFiles settles which files are written: those that weren't left out, and those already
// finished. It also finds out how far any being named got, if a crash cut that short.
func (r *copyRun) chooseFiles() error {
	wanted, err := r.k.wanted(r.j.hash)
	if err != nil {
		return err
	}
	r.j.mu.Lock()
	old := r.j.old
	r.j.mu.Unlock()
	if old != nil {
		// a file that was saved moves with the rest, even if it was left out since
		wanted = append(wanted, old.numbers()...)
		slices.Sort(wanted)
		wanted = slices.Compact(wanted)
	}
	wanted = slices.DeleteFunc(wanted, func(i int) bool { return i >= len(r.plan.files) || r.plan.files[i].pad })
	for _, i := range r.d.numbers() {
		if err := r.d.settle(r.root, i); err != nil {
			return err
		}
		f, _ := r.d.file(i)
		if f.Stage == stageDone || slices.Contains(wanted, i) {
			continue
		}
		if err := ignoreMissing(r.root.Remove(local(r.d.partPath(i, f.Path)))); err != nil {
			return err
		}
		r.d.forgetPieces(i)
		r.d.mu.Lock()
		delete(r.d.files, i)
		r.d.mu.Unlock()
	}
	for _, i := range wanted {
		if _, ok := r.d.file(i); ok {
			continue
		}
		for _, never := range r.k.opts.Never {
			if _, in := beneath(never, filepath.Join(r.d.location, local(r.plan.files[i].path))); in {
				return problemf(nil, "Its files would go in distribyted's own folder")
			}
		}
		r.d.setFile(i, copyFile{Path: r.plan.files[i].path})
		r.d.forgetPieces(i) // written without it, if at all
	}
	r.k.save(r.j)
	return nil
}

// adopt takes files that are there already for the torrent's, if they turn out to be, as when it was
// saved before and deleted without them. All of each is read back, and nothing is written to it.
func (r *copyRun) adopt(ctx context.Context) error {
	there := map[int]*os.File{}
	defer func() {
		for _, f := range there {
			_ = f.Close()
		}
	}()
	was := map[int]os.FileInfo{}
	for _, i := range r.d.numbers() {
		f, _ := r.d.file(i)
		if f.Stage == stageDone || r.parts[i] != nil {
			continue
		}
		fi, err := r.root.Lstat(local(f.Path))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		taken := &takenName{name: f.Path, other: r.k.others(r.d, f.Path)}
		if err != nil || taken.other || !fi.Mode().IsRegular() || fi.Size() != r.plan.files[i].length {
			return taken.problem()
		}
		if there[i], err = r.root.Open(local(f.Path)); err != nil {
			delete(there, i)
			return taken.problem()
		}
		if was[i], err = there[i].Stat(); err != nil {
			return err
		}
	}
	if len(there) == 0 {
		return nil
	}
	pieces := map[int]bool{}
	for i := range there {
		begin, end := r.plan.pieces(i)
		for p := begin; p < end; p++ {
			if pieces[p] {
				continue
			}
			if err := r.yield(ctx); err != nil {
				return err
			}
			if !r.matches(p, there) {
				return (&takenName{name: r.plan.files[i].path}).problem()
			}
			pieces[p] = true
		}
	}
	for i := range there {
		f, _ := r.d.file(i)
		now, err := r.root.Lstat(local(f.Path))
		if err != nil || !os.SameFile(now, was[i]) || now.Size() != was[i].Size() || !now.ModTime().Equal(was[i].ModTime()) {
			return (&takenName{name: f.Path}).problem() // changed as it was read
		}
		if err := ignoreMissing(r.root.Remove(local(r.d.partPath(i, f.Path)))); err != nil {
			return err
		}
		r.d.setFile(i, copyFile{Path: f.Path, Stage: stageDone, Size: now.Size(), ModTime: now.ModTime().UnixNano(), Inode: inode(now), Adopted: true})
	}
	for p := range pieces {
		r.d.setHas(p, false) // what files still to be written share with these is written with them
		segs := r.plan.segments(p)
		if !r.d.whole(segs) || slices.ContainsFunc(segs, func(s segment) bool {
			f, ok := r.d.file(s.file)
			return ok && f.Stage != stageDone
		}) {
			continue
		}
		r.d.setHas(p, true)
		r.k.cache.keepPiece(copyPiece{r.d, p})
		if !r.pt.PieceState(p).Complete {
			r.pt.Piece(p).UpdateCompletion()
		}
	}
	r.k.s.log.Info().Str(dlog.KeyHash, r.j.hash).Int("files", len(there)).Str("location", r.d.location).Msg("files of the torrent were there already")
	r.k.save(r.j)
	return nil
}

// matches reports whether a piece is the torrent's as the files in there have it. What it shares with
// other files has to be here already.
func (r *copyRun) matches(piece int, there map[int]*os.File) bool {
	b := r.buf[:r.plan.pieceSize(piece)]
	hash := func() bool { return sha1.Sum(b) == r.plan.hashes[piece] } //nolint:gosec // as above
	all := true
	for _, s := range r.plan.segments(piece) {
		part := b[s.at : s.at+s.n]
		switch f := there[s.file]; {
		case s.file < 0:
			clear(part)
		case f == nil:
			all = false
		default:
			if _, err := f.ReadAt(part, s.off); err != nil {
				return false
			}
		}
	}
	if all {
		return hash()
	}
	here := r.k.cache.readPiece(r.plan.hash(piece), b) && hash() || r.d.readEdgeAt(piece, b, 0) == nil && hash()
	if !here {
		return false
	}
	for _, s := range r.plan.segments(piece) {
		if f := there[s.file]; f != nil {
			got := make([]byte, s.n)
			if _, err := f.ReadAt(got, s.off); err != nil || !bytes.Equal(got, b[s.at:s.at+s.n]) {
				return false
			}
		}
	}
	return true
}

// openParts opens the files still to be finished, and works out what's missing from them.
func (r *copyRun) openParts() error {
	var closed []int
	for _, i := range r.d.numbers() {
		f, _ := r.d.file(i)
		if f.Stage == stageDone || r.parts[i] != nil {
			continue
		}
		if _, err := r.root.Lstat(local(f.Path)); err == nil {
			return (&takenName{name: f.Path}).problem()
		}
		if _, err := r.root.Lstat(local(r.d.partPath(i, f.Path))); err != nil {
			r.d.forgetPieces(i)
		}
		closed = append(closed, i)
	}
	if len(closed) > 0 {
		if err := r.checkSpace(); err != nil {
			return err
		}
	}
	for _, i := range closed {
		f, _ := r.d.file(i)
		part, made, err := r.d.openPart(r.root, i, f.Path, r.plan.files[i].length)
		if err != nil {
			return err
		}
		r.parts[i] = part
		if made {
			r.d.forgetPieces(i)
		}
	}
	r.todo = r.todo[:0]
	for i := range r.plan.hashes {
		if r.unfinished(i) && r.d.bad[i].Load() || r.d.holds(i) && !r.d.has(i) {
			r.d.setHas(i, false)
			r.todo = append(r.todo, i)
		}
	}
	r.k.save(r.j)
	return nil
}

// unfinished reports whether the piece holds bytes of a file that isn't finished.
func (r *copyRun) unfinished(piece int) bool {
	return slices.ContainsFunc(r.plan.segments(piece), func(s segment) bool { return r.parts[s.file] != nil })
}

// checkSpace makes sure there's room for what's still to be written, beside what others are writing.
func (r *copyRun) checkSpace() error {
	r.k.spacing.Lock()
	defer r.k.spacing.Unlock()
	need := r.d.unwritten() + r.k.limits().SpaceLeft
	if have, ok := r.k.free(r.d.location); ok {
		have = max(have-r.k.spoken(r.j), 0)
		if have < need {
			return problemf(errNoRoom, "Not enough space: %s free, needs %s", humanize.IBytes(uint64(have)), humanize.IBytes(uint64(need)))
		}
	}
	r.k.setSpaced(r.j)
	return nil
}

func (r *copyRun) close() {
	r.j.yielding.Store(false)
	for i := range r.asked {
		r.release(i)
	}
	if err := r.sync(); err != nil {
		r.k.s.log.Warn().Err(err).Str(dlog.KeyHash, r.j.hash).Msg("saving a torrent to disk stopped")
	}
	for _, f := range r.parts {
		_ = f.Close()
	}
	if r.root != nil {
		_ = r.root.Close()
	}
}

// sync has what was written reach the disk before it's recorded as written. When that fails, what was
// written since it last worked is missing again: the system may have dropped it, and says so only once.
func (r *copyRun) sync() error {
	r.savedAt = time.Now()
	if len(r.unsynced) == 0 {
		return nil
	}
	var err error
	for _, f := range r.parts {
		err = errors.Join(err, r.k.sync(f))
	}
	if err != nil {
		for _, i := range r.unsynced {
			r.d.setHas(i, false)
			r.pt.Piece(i).UpdateCompletion()
		}
		err = fmt.Errorf("what was written may not have reached the disk: %w", err)
	}
	r.unsynced = nil
	r.k.save(r.j)
	return err
}

// fetch gets every missing piece and writes it.
func (r *copyRun) fetch(ctx context.Context) error {
	tick := time.NewTicker(keepTick)
	defer tick.Stop()
	r.savedAt, r.progressAt = time.Now(), time.Now()
	r.sweptAt = time.Time{}
	for len(r.todo) > 0 || len(r.asked) > 0 {
		began := time.Now()
		if err := r.collect(ctx); err != nil {
			return err
		}
		if !r.peersKnown { // they leave once it's all there, and it needs them again if it's to stream
			r.peersKnown = r.k.s.recordPeers(r.t)
		}
		if time.Since(r.sweptAt) > keepSweepEvery {
			if err := r.sweep(ctx); err != nil {
				return err
			}
			r.sweptAt = time.Now()
		}
		if err := r.ask(ctx); err != nil {
			return err
		}
		peers := r.t.Stats().ActivePeers
		r.noteYielding(peers)
		if time.Since(r.savedAt) > keepSaveEvery {
			if err := r.sync(); err != nil {
				return err
			}
		}
		if len(r.asked) > 0 {
			r.k.s.offerPeers(r.t)
		}
		if time.Since(r.progressAt) > stallFor(peers) && r.k.othersWait() {
			return errKeepTurn
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		if r.holdsBack() {
			r.progressAt = r.progressAt.Add(time.Since(began))
		}
	}
	return r.sync()
}

// holdsBack reports whether nothing is asked for, as someone watching ran short or comes first.
func (r *copyRun) holdsBack() bool { return r.gaveWay || time.Since(r.hungryAt) < keepBackOff }

// noteYielding has the pages say that it waits for someone watching. It holds back for seconds at a
// time, so they say so from when it has got nothing for a while until it gets a piece, or play ends.
// One that may ask but has nobody to get it from waits for that instead.
func (r *copyRun) noteYielding(peers int) {
	switch {
	case !r.playing || time.Since(r.wroteAt) < yieldingAfter:
		r.j.yielding.Store(false)
	case r.holdsBack():
		r.j.yielding.Store(true)
	case peers == 0:
		r.j.yielding.Store(false)
	}
}

func stallFor(peers int) time.Duration {
	if peers == 0 {
		return keepStallAlone
	}
	return keepStall
}

// collect writes the pieces asked for that have come.
func (r *copyRun) collect(ctx context.Context) error {
	for i := range r.asked {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		st := r.pt.PieceState(i)
		if !st.Complete {
			if st.Ok && st.Priority == torrent.PiecePriorityNone && !st.Checking && !st.Marking {
				// whoever else wanted it, such as a player, has gone or cancelled it for all
				r.release(i)
				r.todo = append([]int{i}, r.todo...)
			}
			continue
		}
		ok, err := r.write(i)
		if err != nil {
			return err
		}
		if !ok {
			// evicted again before it was written
			r.pt.Piece(i).UpdateCompletion()
			r.todo = append([]int{i}, r.todo...)
		}
		r.release(i)
	}
	return nil
}

// sweep writes the pieces that are here already.
func (r *copyRun) sweep(ctx context.Context) error {
	// all in one question to the client, as there can be thousands
	here := make([]bool, 0, len(r.plan.hashes))
	for _, run := range r.t.PieceStateRuns() {
		here = append(here, slices.Repeat([]bool{run.Complete}, run.Length)...)
	}
	rest := r.todo[:0:0]
	for n, i := range r.todo {
		if ctx.Err() != nil {
			r.todo = append(rest, r.todo[n:]...)
			return ctx.Err()
		}
		if i < len(here) && here[i] {
			ok, err := r.write(i)
			if err != nil {
				return err
			}
			if ok {
				continue
			}
			r.pt.Piece(i).UpdateCompletion()
		}
		rest = append(rest, i)
	}
	r.todo = rest
	return nil
}

// ask keeps as much asked for as whoever is watching leaves room for: nothing while they're short
// of data, and a piece at a time while they aren't.
func (r *copyRun) ask(ctx context.Context) error {
	window, pieces := int64(keepWindow), keepWindowPieces
	if capacity, ok := r.k.cache.capacity(); ok {
		// the client asks for no more than the cache holds, even of what doesn't go there
		window = min(window, capacity/int64(4*max(r.k.limits().AtOnce, 1)))
	}
	playing, hungry := r.k.playback()
	if hungry {
		r.hungryAt = time.Now()
	}
	if playing {
		pieces = 1
	}
	r.playing = playing
	r.gaveWay = playing && r.k.limits().StreamsFirst
	if r.holdsBack() {
		pieces = 0
	}
	for i := range r.asked {
		if len(r.asked) <= pieces {
			break
		}
		if !r.pt.PieceState(i).Complete {
			r.release(i)
			r.todo = append([]int{i}, r.todo...)
		}
	}
	var out int64
	for i := range r.asked {
		out += r.plan.pieceSize(i)
	}
	for n := 0; n < len(r.todo) && len(r.asked) < pieces && (out < window || len(r.asked) == 0); {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		i := r.todo[n]
		hash := r.plan.hash(i)
		if r.hashes[hash] {
			n++ // the same piece is on its way
			continue
		}
		r.todo = slices.Delete(r.todo, n, n+1)
		// from another part of the copy, or the one it replaces
		if ok, err := r.write(i); err != nil {
			return err
		} else if ok {
			continue
		}
		st := r.pt.PieceState(i)
		if st.Complete {
			// evicted, and the client may have let its peers go, thinking it had everything
			r.pt.Piece(i).UpdateCompletion()
			r.k.s.offerPeersOnEviction(r.j.hash)
		}
		a := askedPiece{}
		if st.Priority == torrent.PiecePriorityNone {
			a.mine = true
			a.aside = r.k.cache.setAside(hash)
			dfs.WantPieces(r.j.hash, []int{i}, dfs.ReasonKeep)
			r.pt.DownloadPieces(i, i+1)
		}
		r.asked[i] = a
		r.hashes[hash] = true
		out += r.plan.pieceSize(i)
	}
	return nil
}

// release ends asking for a piece.
func (r *copyRun) release(i int) {
	a := r.asked[i]
	hash := r.plan.hash(i)
	delete(r.asked, i)
	delete(r.hashes, hash)
	if a.mine {
		r.pt.CancelPieces(i, i+1)
		dfs.UnwantPieces(r.j.hash, i, i+1)
	}
	if a.aside {
		r.k.cache.bringBack(hash)
		// it may have come in the meantime, and gone with that
		if !r.d.has(i) {
			r.pt.Piece(i).UpdateCompletion()
		}
	}
}

// write writes a piece that's here to the copy, and has the mount read it from there. It reports
// whether the piece was here.
func (r *copyRun) write(i int) (bool, error) {
	b := r.buf[:r.plan.pieceSize(i)]
	hash := r.plan.hash(i)
	right := func(read bool) bool { return read && sha1.Sum(b) == r.plan.hashes[i] } //nolint:gosec // as above
	if !right(r.k.cache.readPiece(hash, b)) && !right(r.d.readEdgeAt(i, b, 0) == nil) {
		return false, nil
	}
	if have, ok := r.k.free(r.d.location); ok && have < int64(len(b))+r.k.limits().floor() {
		return false, problemf(errNoRoom, "The disk is full")
	}
	segs := r.plan.segments(i)
	for _, s := range segs {
		if f := r.parts[s.file]; f != nil {
			if _, err := f.WriteAt(b[s.at:s.at+s.n], s.off); err != nil {
				return false, fmt.Errorf("writing piece %d: %w", i, err)
			}
		}
	}
	if !r.d.whole(segs) {
		if err := r.d.saveEdge(i, b); err != nil {
			return false, fmt.Errorf("writing piece %d: %w", i, err)
		}
	}
	r.unsynced = append(r.unsynced, i)
	r.progressAt = time.Now()
	r.wroteAt = r.progressAt
	r.d.setHas(i, true)
	r.k.cache.keepPiece(copyPiece{r.d, i})
	if !r.pt.PieceState(i).Complete {
		r.pt.Piece(i).UpdateCompletion()
	}
	return true, nil
}

// check reads back every piece of the unfinished files, and returns how many aren't what was
// written, which are then missing again.
func (r *copyRun) check(ctx context.Context) (wrong int, err error) {
	for i := range r.plan.hashes {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if !r.unfinished(i) {
			continue
		}
		if err := r.yield(ctx); err != nil {
			return 0, err
		}
		if !r.d.good(i, r.buf) {
			wrong++
			r.d.bad[i].Store(true)
			r.pt.Piece(i).UpdateCompletion()
		}
	}
	return wrong, nil
}

// yield waits while someone playing is short of data, or comes first: the disk is theirs, too.
func (r *copyRun) yield(ctx context.Context) error {
	for {
		if playing, hungry := r.k.playback(); !hungry && (!playing || !r.k.limits().StreamsFirst) {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(keepTick):
		}
	}
}

// finish gives every file its real name, then removes the copy this one replaces.
func (r *copyRun) finish() error {
	for i, part := range r.parts {
		if err := r.k.sync(part); err != nil {
			r.d.forgetPieces(i)
			return err
		}
		fi, err := part.Stat()
		if err != nil {
			return err
		}
		if err := part.Close(); err != nil {
			return err
		}
		f, _ := r.d.file(i)
		f.Stage, f.Size, f.ModTime, f.Inode = stageNaming, fi.Size(), fi.ModTime().UnixNano(), inode(fi)
		r.d.setFile(i, f)
	}
	// so that a crash from here on leaves it known which files are this copy's
	r.k.save(r.j)
	for i := range r.parts {
		f, _ := r.d.file(i)
		if err := giveName(r.root, r.d.partPath(i, f.Path), f.Path); err != nil {
			if taken := (*takenName)(nil); errors.As(err, &taken) {
				taken.other = r.k.others(r.d, f.Path)
			}
			return err
		}
		f.Stage = stageDone
		r.d.setFile(i, f)
		syncDir(r.root, path.Dir(f.Path))
	}
	clear(r.parts)
	for _, i := range r.d.numbers() {
		f, _ := r.d.file(i)
		f.Kept = true
		r.d.setFile(i, f)
	}

	r.j.mu.Lock()
	old := r.j.old
	r.j.old, r.j.finished, r.j.problem = nil, time.Now(), ""
	r.j.forGood = r.j.forGood || slices.Contains(r.j.owners, keptByHand)
	r.j.mu.Unlock()
	r.k.save(r.j)
	if old != nil {
		r.k.cache.dropKept(func(d *diskCopy) bool { return d == old })
		if err := old.remove(removeAll); err != nil && !errors.Is(err, fs.ErrNotExist) {
			r.k.s.log.Warn().Err(err).Str(dlog.KeyHash, r.j.hash).Str("location", old.location).Msg("removing a moved torrent's old files")
		}
	}
	r.k.s.log.Info().Str(dlog.KeyHash, r.j.hash).Str(dlog.KeyName, r.t.Name()).Str("location", r.d.location).Msg("saved a torrent to disk")
	return nil
}

// syncDir has a file's new name reach the disk, where the system can do that for a folder.
func syncDir(root *os.Root, dir string) {
	if f, err := root.Open(local(dir)); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}
