package torrent

import (
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/anacrolix/torrent/metainfo"
)

// copyPlan is how a torrent's pieces are laid out over its files, for a copy of them on disk.
type copyPlan struct {
	files    []planFile // in the torrent's order, which is by offset
	hashes   [][metainfo.HashSize]byte
	pieceLen int64
	length   int64 // the last piece ends here
}

type planFile struct {
	path           string // slash separated, beneath the folder the copy goes in
	offset, length int64
	pad            bool // zeros that line up the next file (BEP 47), never written
}

// segment is a part of a piece: n bytes from at in the piece, from off in the file.
type segment struct {
	file       int // -1 for zeros between files
	at, off, n int64
}

// planCopy lays out info's files. It fails for a torrent with a name that could lead out of the
// folder the copy goes in, or isn't a file name on this system.
func planCopy(info *metainfo.Info) (*copyPlan, error) {
	n := info.NumPieces()
	if !info.HasV1() || info.PieceLength <= 0 || len(info.Pieces) != n*metainfo.HashSize {
		return nil, problemf(nil, "Only torrents with version 1 piece hashes can be saved")
	}
	p := &copyPlan{pieceLen: info.PieceLength, hashes: make([][metainfo.HashSize]byte, n)}
	for i := range n {
		copy(p.hashes[i][:], info.Pieces[i*metainfo.HashSize:])
	}
	seen := map[string]bool{}
	for _, f := range info.UpvertedFiles() {
		pf := planFile{offset: f.TorrentOffset, length: f.Length, pad: strings.Contains(f.Attr, "p")}
		if !pf.pad {
			name := append([]string{info.BestName()}, f.BestPath()...)
			var err error
			if pf.path, err = safePath(name); err != nil {
				return nil, problemf(err, "The torrent has a file name that isn't safe to write")
			}
			if seen[pf.path] {
				return nil, problemf(nil, "The torrent has two files with the same name")
			}
			seen[pf.path] = true
		}
		p.files = append(p.files, pf)
		p.length = max(p.length, pf.offset+pf.length)
	}
	return p, nil
}

// safePath joins a file's path in its torrent, whose maker can have put anything in it.
func safePath(components []string) (string, error) {
	for _, c := range components {
		if c == "" || c == "." || c == ".." || strings.ContainsAny(c, "/\\\x00") {
			return "", fmt.Errorf("unsafe path %q", components)
		}
	}
	p := strings.Join(components, "/")
	if _, err := filepath.Localize(p); err != nil {
		return "", fmt.Errorf("unsafe path %q: %w", components, err)
	}
	return p, nil
}

func (p *copyPlan) hash(piece int) string { return hex.EncodeToString(p.hashes[piece][:]) }

func (p *copyPlan) pieceSize(piece int) int64 {
	return min(p.pieceLen, p.length-int64(piece)*p.pieceLen)
}

// segments splits a piece between the files it holds bytes of.
func (p *copyPlan) segments(piece int) []segment {
	start := int64(piece) * p.pieceLen
	end := start + p.pieceSize(piece)
	i := sort.Search(len(p.files), func(i int) bool { return p.files[i].offset+p.files[i].length > start })
	var out []segment
	pos := start
	for ; i < len(p.files) && p.files[i].offset < end; i++ {
		f := p.files[i]
		if f.length == 0 {
			continue
		}
		if f.offset > pos {
			out = append(out, segment{file: -1, at: pos - start, n: f.offset - pos})
			pos = f.offset
		}
		n := min(f.offset+f.length, end) - pos
		s := segment{file: i, at: pos - start, off: pos - f.offset, n: n}
		if f.pad {
			s.file = -1
		}
		out = append(out, s)
		pos += n
	}
	if pos < end {
		out = append(out, segment{file: -1, at: pos - start, n: end - pos})
	}
	return out
}

// pieces is the range of pieces that hold a file's bytes.
func (p *copyPlan) pieces(file int) (begin, end int) {
	f := p.files[file]
	if f.length == 0 {
		return 0, 0
	}
	return int(f.offset / p.pieceLen), int((f.offset+f.length-1)/p.pieceLen) + 1
}

// keepProblem is why a copy stopped: a short line for the web interface, and what happened.
type keepProblem struct {
	short string
	err   error
}

func problemf(err error, short string, args ...any) error {
	return &keepProblem{short: fmt.Sprintf(short, args...), err: err}
}

func (p *keepProblem) Error() string {
	if p.err == nil {
		return p.short
	}
	return p.short + ": " + p.err.Error()
}

func (p *keepProblem) Unwrap() error { return p.err }

// shortProblem is err as a line for the web interface.
func shortProblem(err error) string {
	if p := (*keepProblem)(nil); errors.As(err, &p) {
		return p.short
	}
	if isDiskFull(err) {
		return "The disk is full"
	}
	return "Couldn't write to the folder"
}
