package media

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// xing is an MP3 frame whose Xing header counts frames.
func xing(frames uint32) []byte {
	x := make([]byte, 4+32+12)
	copy(x, []byte{0xFF, 0xFB, 0x90, 0x00})
	copy(x[36:], "Xing")
	x[43] = 1
	binary.BigEndian.PutUint32(x[44:], frames)
	return x
}

// vbriMP3 is a mono MPEG-2 frame whose VBRI header counts frames.
func vbriMP3(frames uint32) []byte {
	b := make([]byte, 128)
	copy(b, []byte{0xFF, 0xF3, 0x40, 0xC0}) // 22050 Hz, 576 samples a frame
	copy(b[36:], "VBRI")
	binary.BigEndian.PutUint32(b[50:], frames)
	return b
}

func mvhd(scale, ticks uint32) []byte {
	b := make([]byte, 20)
	binary.BigEndian.PutUint32(b[12:], scale)
	binary.BigEndian.PutUint32(b[16:], ticks)
	return mp4Box("mvhd", b)
}

func wideBox(size uint64, typ string, data []byte) []byte {
	b := append([]byte{0, 0, 0, 1}, typ...)
	b = binary.BigEndian.AppendUint64(b, size)
	return append(b, data...)
}

func flacHeader(rate, samples uint64) []byte {
	b := make([]byte, 42)
	copy(b, "fLaC")
	binary.BigEndian.PutUint64(b[18:], rate<<44|samples)
	return b
}

func TestMP3_VBRI(t *testing.T) {
	d, ok := dur(t, vbriMP3(22050), "a.mp3")
	require.True(t, ok)
	require.Equal(t, 576*time.Second, d)
}

// What's inside the tag, such as a cover, can look like a frame: it's skipped whole. The
// tag's 47 bytes share bits with the 10 of its header, which were once ORed rather than added.
func TestMP3_SkipsTheWholeTag(t *testing.T) {
	tag := make([]byte, 47)
	copy(tag[38:], []byte{0xFF, 0xFB, 0x10, 0x00}) // 32 kbit/s, inside the tag
	b := append([]byte("ID3\x04\x00\x00\x00\x00\x00\x2F"), tag...)
	b = append(b, xing(1000)...)
	d, ok := dur(t, b, "a.mp3")
	require.True(t, ok)
	frames, rate := 1000.0, 44100.0
	require.Equal(t, time.Duration(frames*1152/rate*float64(time.Second)), d)
}

func TestMP3_TagLongerThanTheFile(t *testing.T) {
	_, ok := dur(t, []byte("ID3\x04\x00\x00\x7F\x7F\x7F\x7Fabc"), "a.mp3")
	require.False(t, ok)
}

func TestMP4_BoxSizes(t *testing.T) {
	moov := mp4Box("moov", mvhd(1000, 60_000))
	for name, file := range map[string][]byte{
		"64-bit media data": append(wideBox(16+100, "mdat", make([]byte, 100)), moov...),
		"moov to the end":   append([]byte{0, 0, 0, 0}, moov[4:]...),
	} {
		d, ok := dur(t, file, "a.mp4")
		require.True(t, ok, name)
		require.Equal(t, time.Minute, d, name)
	}
	for name, file := range map[string][]byte{
		"past the largest offset": append(mp4Box("ftyp"), wideBox(math.MaxInt64, "mdat", moov)...),
		"negative":                append(wideBox(math.MaxUint64, "mdat", nil), moov...),
		"smaller than its header": append([]byte{0, 0, 0, 4, 'f', 'r', 'e', 'e'}, moov...),
		"no timescale":            mp4Box("moov", mvhd(0, 60_000)),
		"unknown duration":        mp4Box("moov", mvhd(1000, math.MaxUint32)),
	} {
		_, ok := dur(t, file, "a.mp4")
		require.False(t, ok, name)
	}
}

func TestMatroska_Unusual(t *testing.T) {
	head := el([]byte{0x1A, 0x45, 0xDF, 0xA3}, []byte{0x42, 0x82, 0x84, 'w', 'e', 'b', 'm'})
	info := el([]byte{0x15, 0x49, 0xA9, 0x66},
		el([]byte{0x7B, 0xA9}, []byte("a title longer than eight bytes")),
		el([]byte{0x44, 0x89}, f64(60_000)))
	segment := func(body ...[]byte) []byte {
		return bytes.Join(append([][]byte{head, {0x18, 0x53, 0x80, 0x67, 0xFF}}, body...), nil) // no known size, as a live recording has
	}
	d, ok := dur(t, segment(info), "a.mkv")
	require.True(t, ok)
	require.Equal(t, time.Minute, d)

	cluster := el([]byte{0x1F, 0x43, 0xB6, 0x75}, make([]byte, 10))
	_, ok = dur(t, segment(cluster, info), "a.mkv")
	require.False(t, ok, "nothing past the first cluster is read, as it would be downloaded")
	_, ok = dur(t, append(head, info...), "a.mkv")
	require.False(t, ok, "no segment")
	_, ok = dur(t, mkv([]byte{0}, f64(60_000)), "a.mkv")
	require.False(t, ok, "a timescale of 0")
}

// A file cut short anywhere, as one still downloading may be, has a duration or doesn't, and
// never panics.
func TestTruncated(t *testing.T) {
	for name, b := range samples() {
		_, ok := dur(t, b, name)
		require.True(t, ok, name)
		for n := range len(b) {
			d, ok := dur(t, b[:n], name)
			require.Equal(t, ok, d > 0, "%s cut to %d", name, n)
		}
		_, ok = dur(t, b[:min(len(b), 12)], name)
		require.False(t, ok, name)
	}
}

// realSamples are files that other tools made.
func realSamples(t testing.TB) map[string][]byte {
	out := map[string][]byte{}
	for _, kind := range []string{"film", "song"} {
		names, err := filepath.Glob("../testenv/testdata/formats/" + kind + ".*")
		require.NoError(t, err)
		require.NotEmpty(t, names)
		for _, p := range names {
			b, err := os.ReadFile(p) //nolint:gosec // G304: this repository's own samples
			require.NoError(t, err)
			out[filepath.Base(p)] = b
		}
	}
	return out
}

func TestTruncated_RealFiles(t *testing.T) {
	for name, b := range realSamples(t) {
		for n := 0; n < len(b); n += 1 + len(b)/300 {
			d, ok := dur(t, b[:n], name)
			require.Equal(t, ok, d > 0, "%s cut to %d", name, n)
		}
	}
}

func samples() map[string][]byte {
	return map[string][]byte{
		"a.mkv":  mkv(nil, f64(60_000)),
		"a.mp4":  append(mp4Box("ftyp", []byte("isom")), mp4Box("moov", mvhd(1000, 60_000))...),
		"a.flac": flacHeader(44100, 441000),
		"a.mp3":  append([]byte("ID3\x04\x00\x00\x00\x00\x00\x00"), xing(1000)...),
	}
}

func FuzzDuration(f *testing.F) {
	for name, b := range samples() {
		f.Add(name, b)
	}
	for name, b := range realSamples(f) {
		f.Add(name, b)
	}
	f.Add("a.mp3", []byte("ID3\x04\x00\x00\x7F\x7F\x7F\x7Fabc"))
	f.Add("a.mp4", wideBox(math.MaxInt64, "mdat", nil))
	f.Add("a.mp3", vbriMP3(10))
	f.Fuzz(func(t *testing.T, name string, b []byte) {
		d, ok := Duration(bytes.NewReader(b), int64(len(b)), name)
		if ok != (d > 0) {
			t.Fatalf("%s: %v, %v", name, d, ok)
		}
	})
}
