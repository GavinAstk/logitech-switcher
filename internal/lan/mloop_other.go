//go:build !unix

package lan

import "net"

// setMulticastLoop is a no-op: winsock's setsockopt is not exposed through
// the syscall package, and cross-host delivery (the real use case) works
// with the default. Same-host discovery relies on static [[peers]] there.
func setMulticastLoop(*net.UDPConn) {}
