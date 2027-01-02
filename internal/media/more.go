package media

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"time"
)

// ticksAt is how long n ticks last at perSecond of them.
func ticksAt(n, perSecond float64) (time.Duration, error) {
	d := n / perSecond * float64(time.Second)
	if !(d > 0 && d < math.MaxInt64) {
		return 0, errNotFound
	}
	return time.Duration(d), nil
}

// tail reads up to n bytes off the end of a file of size bytes.
func tail(r io.ReaderAt, size int64, n int) ([]byte, error) {
	n = int(min(int64(n), size))
	return readAt(r, size-int64(n), n)
}

// --- Ogg: the first page's sample rate, and the last page's position ---

const (
	// maxOggPage is the longest a page can be, so the last one starts within it of the end.
	maxOggPage = 65307
	// oggHeader is a page's header before its table of segments.
	oggHeader = 27
	opusRate  = 48000
)

func ogg(r io.ReaderAt, size int64) (time.Duration, error) {
	b, err := readAt(r, 0, int(min(size, 512)))
	if err != nil {
		return 0, err
	}
	if len(b) < oggHeader || string(b[:4]) != "OggS" || len(b) < oggHeader+int(b[26])+30 {
		return 0, errNotFound
	}
	serial, first := b[14:18], b[oggHeader+int(b[26]):]
	var rate, skip float64
	switch {
	case bytes.HasPrefix(first, []byte("OpusHead")):
		rate, skip = opusRate, float64(binary.LittleEndian.Uint16(first[10:]))
	case bytes.HasPrefix(first, []byte("\x01vorbis")):
		rate = float64(binary.LittleEndian.Uint32(first[12:]))
	default:
		return 0, errNotFound
	}
	end, err := tail(r, size, maxOggPage)
	if err != nil {
		return 0, err
	}
	for i := len(end) - oggHeader; i >= 0; i-- {
		if string(end[i:i+4]) != "OggS" || !bytes.Equal(end[i+14:i+18], serial) {
			continue
		}
		// -1 when nothing ends on the page
		if pos := int64(binary.LittleEndian.Uint64(end[i+6:])); pos >= 0 {
			return ticksAt(float64(pos)-skip, rate)
		}
	}
	return 0, errNotFound
}

// --- WAV and AVI: RIFF chunks ---

// maxChunks bounds how many chunks are stepped over for the one looked for.
const maxChunks = 64

// findChunk is the data and size of the first chunk between off and end called id, or the first
// list of that kind.
func findChunk(r io.ReaderAt, off, end int64, id string) (int64, int64, error) {
	for range maxChunks {
		if off+8 > end {
			break
		}
		h, err := readAt(r, off, 8)
		if err != nil {
			return 0, 0, err
		}
		size := int64(binary.LittleEndian.Uint32(h[4:]))
		if string(h[:4]) == id {
			return off + 8, size, nil
		}
		if string(h[:4]) == "LIST" && size >= 4 {
			kind, err := readAt(r, off+8, 4)
			if err != nil {
				return 0, 0, err
			}
			if string(kind) == id {
				return off + 12, size - 4, nil
			}
		}
		off += 8 + size + size&1
	}
	return 0, 0, errNotFound
}

func riff(r io.ReaderAt, kind string) error {
	h, err := readAt(r, 0, 12)
	if err != nil {
		return err
	}
	if string(h[:4]) != "RIFF" || string(h[8:]) != kind {
		return errNotFound
	}
	return nil
}

func wav(r io.ReaderAt, size int64) (time.Duration, error) {
	if err := riff(r, "WAVE"); err != nil {
		return 0, err
	}
	format, _, err := findChunk(r, 12, size, "fmt ")
	if err != nil {
		return 0, err
	}
	b, err := readAt(r, format+8, 4)
	if err != nil {
		return 0, err
	}
	data, n, err := findChunk(r, 12, size, "data")
	if err != nil {
		return 0, err
	}
	// one being written, or too long for its header, has no size of its own
	return ticksAt(float64(min(n, size-data)), float64(binary.LittleEndian.Uint32(b)))
}

func avi(r io.ReaderAt, size int64) (time.Duration, error) {
	if err := riff(r, "AVI "); err != nil {
		return 0, err
	}
	off, n, err := findChunk(r, 12, size, "hdrl")
	if err != nil {
		return 0, err
	}
	for end := off + n; off < end; {
		stream, n, err := findChunk(r, off, end, "strl")
		if err != nil {
			return 0, err
		}
		off = stream + n + n&1
		head, n, err := findChunk(r, stream, stream+n, "strh")
		if err != nil || n < 36 {
			continue
		}
		b, err := readAt(r, head, 36)
		if err != nil {
			return 0, err
		}
		if string(b[:4]) == "vids" {
			scale, rate, length := binary.LittleEndian.Uint32(b[20:]), binary.LittleEndian.Uint32(b[24:]), binary.LittleEndian.Uint32(b[32:])
			return ticksAt(float64(length)*float64(scale), float64(rate))
		}
	}
	return 0, errNotFound
}

// --- WMV: the header's file properties ---

var (
	asfHeader     = []byte{0x30, 0x26, 0xB2, 0x75, 0x8E, 0x66, 0xCF, 0x11, 0xA6, 0xD9, 0x00, 0xAA, 0x00, 0x62, 0xCE, 0x6C}
	asfProperties = []byte{0xA1, 0xDC, 0xAB, 0x8C, 0x47, 0xA9, 0xCF, 0x11, 0x8E, 0xE4, 0x00, 0xC0, 0x0C, 0x20, 0x53, 0x65}
)

func asf(r io.ReaderAt, _ int64) (time.Duration, error) {
	h, err := readAt(r, 0, 30)
	if err != nil || !bytes.Equal(h[:16], asfHeader) {
		return 0, errNotFound
	}
	off := int64(30)
	for range maxChunks {
		h, err := readAt(r, off, 24)
		if err != nil {
			return 0, err
		}
		if bytes.Equal(h[:16], asfProperties) {
			b, err := readAt(r, off+64, 24)
			if err != nil {
				return 0, err
			}
			// in tenths of a microsecond, with the milliseconds a player buffers first
			play, preroll := binary.LittleEndian.Uint64(b), binary.LittleEndian.Uint64(b[16:])
			return ticksAt(float64(play)/1e7-float64(preroll)/1e3, 1)
		}
		n := int64(binary.LittleEndian.Uint64(h[16:]))
		if n < 24 || n > math.MaxInt64-off {
			break
		}
		off += n
	}
	return 0, errNotFound
}

// --- MPEG transport streams: the clock at the start and at the end ---

const (
	tsPacket = 188
	// maxTSScan is how much of each end is searched for a clock, sent ten times a second.
	maxTSScan = 2 << 20
	tsClock   = 90000
	tsWrap    = 1 << 33
	// maxTSWrapped is the longest a file whose clock ends below where it started is taken to play.
	maxTSWrapped = 4 * 3600 * tsClock
)

func transportStream(r io.ReaderAt, size int64) (time.Duration, error) {
	n := int(min(size, maxTSScan))
	start, err := readAt(r, 0, n)
	if err != nil {
		return 0, err
	}
	// M2TS has four bytes before each packet
	step, at := tsPacket, 0
	if len(start) > 2*(tsPacket+4) && start[0] != 0x47 && start[4] == 0x47 {
		step, at = tsPacket+4, 4
	}
	var pid, first, last int64 = -1, 0, 0
	for ; at+tsPacket <= len(start); at += step {
		if p, c, ok := clock(start[at : at+tsPacket]); ok {
			pid, first = p, c
			break
		}
	}
	if pid < 0 {
		return 0, errNotFound
	}
	end, err := tail(r, size, n)
	if err != nil {
		return 0, err
	}
	// packets from the first still line up at the end
	offset := size - int64(len(end))
	at = int((int64(step) - offset%int64(step)) % int64(step))
	if step > tsPacket {
		at += 4
	}
	found := false
	for ; at+tsPacket <= len(end); at += step {
		if p, c, ok := clock(end[at : at+tsPacket]); ok && p == pid {
			last, found = c, true
		}
	}
	if !found {
		return 0, errNotFound
	}
	played := last - first
	if played < 0 {
		// it starts again every 26 hours, or wherever two recordings were joined, which says nothing
		if played += tsWrap; played > maxTSWrapped {
			return 0, errNotFound
		}
	}
	return ticksAt(float64(played), tsClock)
}

// clock is the program and clock a packet carries, if it does.
func clock(p []byte) (pid, ticks int64, ok bool) {
	// an adaptation field, long enough, with its clock flag set
	if p[0] != 0x47 || p[3]&0x20 == 0 || p[4] < 7 || p[5]&0x10 == 0 {
		return 0, 0, false
	}
	return int64(p[1]&0x1F)<<8 | int64(p[2]), int64(binary.BigEndian.Uint32(p[6:]))<<1 | int64(p[10]>>7), true
}
