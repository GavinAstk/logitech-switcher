//go:build unix

package lan

import (
	"net"
	"syscall"
)

// setMulticastLoop turns IP_MULTICAST_LOOP on so hellos are also delivered
// to sockets on the SAME host (loopback multicast). Go's
// ListenMulticastUDP leaves it off. Best effort: failure only loses same-host
// discovery, never cross-host.
func setMulticastLoop(c *net.UDPConn) {
	sc, err := c.SyscallConn()
	if err != nil {
		return
	}
	_ = sc.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_LOOP, 1)
	})
}
