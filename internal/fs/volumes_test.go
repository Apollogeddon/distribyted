package fs

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/anacrolix/torrent"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// A read after the last close fails: it would open a reader that nothing closes.
func TestSplitReaders_StayClosed(t *testing.T) {
	part := &torrentFile{path: "a.zip.001", len: 10, timeout: 5, stats: &readStats{}, log: zerolog.Nop()}
	opened := 0
	part.readerFunc = func() torrent.Reader { opened++; return &stubTorrentReader{data: make([]byte, 10)} }
	j := &joinedReader{}
	require.Equal(t, int64(10), j.join([]*torrentFile{part}))
	_, err := j.ReadAt(make([]byte, 5), 0)
	require.NoError(t, err)
	require.NoError(t, j.Close())
	_, err = j.ReadAt(make([]byte, 5), 0)
	require.ErrorIs(t, err, os.ErrClosed)
	require.Equal(t, 1, opened)

	opened = 0
	s := &seekReader{size: 10, open: func() (io.ReadSeekCloser, error) {
		opened++
		return struct {
			io.ReadSeeker
			io.Closer
		}{bytes.NewReader(make([]byte, 10)), io.NopCloser(nil)}, nil
	}}
	_, err = s.ReadAt(make([]byte, 5), 0)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, err = s.ReadAt(make([]byte, 5), 0)
	require.ErrorIs(t, err, os.ErrClosed)
	require.Equal(t, 1, opened)
}
