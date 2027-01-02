package media

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var le = binary.LittleEndian

// oggPage is a page of stream 7 that ends at position pos.
func oggPage(pos int64, data []byte) []byte {
	b := append([]byte("OggS"), 0, 0)
	b = le.AppendUint64(b, uint64(pos))
	b = append(le.AppendUint32(b, 7), make([]byte, 8)...)
	return append(append(b, 1, byte(len(data))), data...)
}

func TestOgg(t *testing.T) {
	opus := append([]byte("OpusHead\x01\x02"), 0x38, 0x01) // skips 312
	opus = append(opus, make([]byte, 30)...)
	body := make([]byte, 3*maxOggPage)
	file := bytes.Join([][]byte{oggPage(0, opus), body, oggPage(60*opusRate+312, []byte("last")), oggPage(-1, []byte("unfinished"))}, nil)
	d, ok := dur(t, file, "song.opus")
	require.True(t, ok)
	require.Equal(t, time.Minute, d)

	vorbis := le.AppendUint32([]byte("\x01vorbis\x00\x00\x00\x00\x02"), 44100)
	vorbis = append(vorbis, make([]byte, 20)...)
	d, ok = dur(t, append(oggPage(0, vorbis), oggPage(44100*90, nil)...), "song.ogg")
	require.True(t, ok)
	require.Equal(t, 90*time.Second, d)

	for _, b := range [][]byte{nil, []byte("OggS"), oggPage(0, make([]byte, 60)), oggPage(0, opus), body} {
		_, ok = dur(t, b, "song.ogg")
		require.False(t, ok)
	}
}

func chunk(id string, data ...[]byte) []byte {
	body := bytes.Join(data, nil)
	b := append(le.AppendUint32([]byte(id), uint32(len(body))), body...)
	return append(b, make([]byte, len(body)%2)...)
}

func TestWAV(t *testing.T) {
	format := make([]byte, 16)
	le.PutUint32(format[8:], 1000)
	d, ok := dur(t, chunk("RIFF", []byte("WAVE"), chunk("JUNK", []byte("odd")), chunk("fmt ", format), chunk("data", make([]byte, 5000))), "a.wav")
	require.True(t, ok)
	require.Equal(t, 5*time.Second, d)

	for _, b := range [][]byte{
		nil, chunk("RIFF", []byte("AVI ")), chunk("RIFF", []byte("WAVE")), chunk("RIFF", []byte("WAVE"), chunk("fmt ", format)),
		chunk("RIFF", []byte("WAVE"), chunk("fmt ", make([]byte, 16)), chunk("data", []byte("no rate"))),
	} {
		_, ok = dur(t, b, "a.wav")
		require.False(t, ok)
	}
}

func TestAVI(t *testing.T) {
	stream := func(kind string, scale, rate, length uint32) []byte {
		h := make([]byte, 56)
		copy(h, kind)
		le.PutUint32(h[20:], scale)
		le.PutUint32(h[24:], rate)
		le.PutUint32(h[32:], length)
		return chunk("LIST", []byte("strl"), chunk("strh", h), chunk("strf", []byte("x")))
	}
	file := func(streams ...[]byte) []byte {
		return chunk("RIFF", []byte("AVI "), chunk("LIST", append([][]byte{[]byte("hdrl"), chunk("avih", make([]byte, 56))}, streams...)...), chunk("LIST", []byte("movi")))
	}
	d, ok := dur(t, file(stream("auds", 1, 1, 9), stream("vids", 1001, 24000, 24000)), "a.avi")
	require.True(t, ok)
	require.Equal(t, 1001*time.Second, d)

	for _, b := range [][]byte{nil, file(), file(stream("auds", 1, 1, 9)), file(stream("vids", 1, 0, 9))} {
		_, ok = dur(t, b, "a.avi")
		require.False(t, ok)
	}
}

func TestASF(t *testing.T) {
	object := func(id, data []byte) []byte {
		return append(le.AppendUint64(bytes.Clone(id), uint64(24+len(data))), data...)
	}
	props := make([]byte, 80)
	le.PutUint64(props[40:], uint64((time.Minute+3*time.Second)/100))
	le.PutUint64(props[56:], 3000)
	head := append(object(asfHeader, nil), make([]byte, 6)...)
	d, ok := dur(t, bytes.Join([][]byte{head, object(make([]byte, 16), []byte("other")), object(asfProperties, props)}, nil), "a.wmv")
	require.True(t, ok)
	require.Equal(t, time.Minute, d)

	for _, b := range [][]byte{nil, head, append(head, make([]byte, 60)...), append(head, object(asfProperties, make([]byte, 80))...)} {
		_, ok = dur(t, b, "a.wmv")
		require.False(t, ok)
	}
}

func TestTransportStream(t *testing.T) {
	packet := func(pid byte, ticks int64) []byte {
		p := make([]byte, tsPacket)
		p[0], p[2], p[3] = 0x47, pid, 0x10
		if ticks >= 0 {
			p[3], p[4], p[5] = 0x30, 7, 0x10
			binary.BigEndian.PutUint32(p[6:], uint32(ticks>>1))
			p[10] = byte(ticks&1) << 7
		}
		return p
	}
	stream := func(prefix int, first, last int64) []byte {
		var b []byte
		add := func(p []byte) { b = append(append(b, make([]byte, prefix)...), p...) }
		add(packet(1, -1))
		add(packet(1, first))
		for range 2 * maxTSScan / tsPacket {
			add(packet(1, -1))
		}
		add(packet(1, last))
		add(packet(2, 5)) // another program's clock
		return b
	}
	for name, prefix := range map[string]int{"a.ts": 0, "a.m2ts": 4} {
		d, ok := dur(t, stream(prefix, 90001, 90001+90000*60), name)
		require.True(t, ok, name)
		require.Equal(t, time.Minute, d, name)
		// the clock starts again every 26 hours
		d, ok = dur(t, stream(prefix, tsWrap-90000, 90000), name)
		require.True(t, ok, name)
		require.Equal(t, 2*time.Second, d, name)
		// one joined from two recordings ends before it started
		_, ok = dur(t, stream(prefix, 10*3600*90000, 1200*90000), name)
		require.False(t, ok, name)
	}
	for _, b := range [][]byte{nil, packet(1, -1), packet(1, 5), []byte("const a: string = 'typescript'")} {
		_, ok := dur(t, b, "a.ts")
		require.False(t, ok)
	}
}
