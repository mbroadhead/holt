// Package ports hands out free host ports.
package ports

import (
	"fmt"
	"net"
	"strconv"
)

const (
	Low  = 20000
	High = 29999
)

// Free reports whether nothing on this machine listens on port, on loopback or any address.
func Free(port int) bool {
	for _, host := range []string{"127.0.0.1", ""} {
		l, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return false
		}
		l.Close()
	}
	return true
}

// Next returns the lowest port in range that is neither taken in the registry nor bound.
// shortcut: another setup's registry is not read, so a port it holds for a
// stopped instance can be handed out here; read every setup's registry if clashes show up.
func Next(taken map[int]bool) (int, error) {
	for p := Low; p <= High; p++ {
		if !taken[p] && Free(p) {
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free port between %d and %d", Low, High)
}
