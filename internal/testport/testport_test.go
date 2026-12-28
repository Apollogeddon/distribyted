package testport

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestListen(t *testing.T) {
	refused := errors.New("subsequent listen: listen udp4 :63001: bind: forbidden by its access permissions")
	var ports []int
	got, err := Listen(func(port int) (string, error) {
		ports = append(ports, port)
		if len(ports) < 3 {
			return "", refused
		}
		return "up", nil
	})
	require.NoError(t, err)
	require.Equal(t, "up", got)
	require.Len(t, ports, 3)
	require.Zero(t, ports[0])
	require.NotZero(t, ports[1])

	calls := 0
	_, err = Listen(func(int) (string, error) { calls++; return "", refused })
	require.ErrorIs(t, err, refused)
	require.Equal(t, tries, calls)

	calls = 0
	_, err = Listen(func(int) (string, error) { calls++; return "", errors.New("no such folder") })
	require.Error(t, err)
	require.Equal(t, 1, calls, "nothing else is tried again")
}
