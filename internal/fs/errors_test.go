package fs

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Something made under a file isn't kept half there: it could be opened though no folder
// listed it, and would count as a link to its torrent, which then never went.
func TestStorage_AddUnderAFileLeavesNothing(t *testing.T) {
	c, err := NewContainerFs(nil)
	require.NoError(t, err)
	require.NoError(t, c.s.Add(&hashedFile{NewMemoryFile([]byte("film")), "h1"}, "/film.mkv"))
	require.NoError(t, c.s.Add(&hashedFile{NewMemoryFile([]byte("film")), "h2"}, "/other.mkv"))

	require.Error(t, c.Link("/other.mkv", "/film.mkv/link.mkv"))
	_, err = c.Open("/film.mkv/link.mkv")
	require.Error(t, err)

	var gone []string
	c.OnLastReferenceRemoved(func(h string) { gone = append(gone, h) })
	require.NoError(t, c.Remove("/other.mkv"))
	require.Equal(t, []string{"h2"}, gone)
}
