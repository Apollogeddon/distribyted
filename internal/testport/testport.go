// Package testport helps tests listen on a port that nothing else has.
package testport

import (
	"net"
	"strings"
)

const tries = 10

// Listen starts something that listens on one port for both TCP and UDP, with port 0 for any. The
// system picks that by what's free for TCP, and on Windows, which reserves ranges of ports for each
// protocol, it can be one UDP isn't allowed, as can all those tried after it. So on a listen error it
// tries again, with a port that's free for UDP.
func Listen[T any](start func(port int) (T, error)) (T, error) {
	v, err := start(0)
	for n := 1; n < tries && err != nil && strings.Contains(err.Error(), "listen"); n++ {
		port, perr := freeUDP()
		if perr != nil {
			return v, err
		}
		v, err = start(port)
	}
	return v, err
}

func freeUDP() (int, error) {
	c, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port, nil //nolint:forcetypeassert // it always is one
}
