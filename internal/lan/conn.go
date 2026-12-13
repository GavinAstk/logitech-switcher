package lan

import (
	"bufio"
	"net"
	"sync"
	"time"
)

// Conn is an authenticated line connection over TCP. Every read is bounded by
// idleTimeout: an app-level ping from the peer (every ~10s) refreshes it, so
// a socket whose path died silently — dual-homed failover, AP hiccup — is
// detected in tens of seconds instead of the minutes a dead TCP can linger
// while both UIs still claim "online".
type Conn struct {
	c           net.Conn
	r           *bufio.Reader
	psk         []byte
	wmu         sync.Mutex // one frame per write() on the wire, always
	idleTimeout time.Duration

	// OnBad, when set, receives every junk/unauthenticated frame dropped
	// during resync — corruption stays visible without the connection dying.
	OnBad func(error)
}

const idleTimeout = 45 * time.Second

// Dial connects and establishes an authenticated line channel.
func Dial(addr string, psk []byte, timeout time.Duration) (*Conn, error) {
	c, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, err
	}
	return NewConn(c, psk), nil
}

// NewConn wraps an already-accepted connection.
func NewConn(c net.Conn, psk []byte) *Conn {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(10 * time.Second) // kernel backstop below the app-level one
	}
	return &Conn{c: c, r: bufio.NewReader(c), psk: psk, idleTimeout: idleTimeout}
}

func (c *Conn) RemoteAddr() string { return c.c.RemoteAddr().String() }

func (c *Conn) Write(f *Frame) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return WriteFrame(c.c, c.psk, f)
}

func (c *Conn) Read() (*Frame, error) {
	_ = c.c.SetReadDeadline(time.Now().Add(c.idleTimeout))
	defer c.c.SetReadDeadline(time.Time{})
	return readFrame(c.r, c.psk, 2*time.Minute, c.OnBad)
}

func (c *Conn) Close() error { return c.c.Close() }
