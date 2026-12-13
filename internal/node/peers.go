package node

import (
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/GavinAstk/logitech-switcher/internal/lan"
)

// peerConns keeps one long-lived authenticated TCP connection per peer and
// also serves inbound connections (either side may dial first; duplicate
// connections are harmless — replies always go back out the connection a
// request arrived on, never an assumed outbound one).
//
// Identity is the peer NAME, never the address: a dual-homed machine (wired +
// Wi-Fi on one router) announces itself from both IPs and either may be the
// live path at any moment. An address change therefore only re-keys the
// dial target for the next (re)connect — a working connection is never torn
// down because some hello came from a different source IP.
type peerConns struct {
	log     *slog.Logger
	psk     []byte
	onFrame func(*lan.Conn, *lan.Frame)

	mu  sync.Mutex
	pcs map[string]*peerConn   // keyed by peer name: one machine = one peer
	inb map[*lan.Conn]struct{} // accepted inbound conns; gives use them too
}

type peerConn struct {
	mu    sync.Mutex
	c     *lan.Conn // nil while reconnecting
	addrs []string  // every address seen for this name; [0] = preferred, re-keyed by hellos
	name  string
	pc    *peerConns
	stop  chan struct{}
	once  sync.Once
}

func newPeerConns(log *slog.Logger, psk []byte, onFrame func(*lan.Conn, *lan.Frame)) *peerConns {
	return &peerConns{log: log, psk: psk, onFrame: onFrame,
		pcs: map[string]*peerConn{}, inb: map[*lan.Conn]struct{}{}}
}

// ensure keeps one dial loop per peer name. First sighting starts the loop;
// later sightings from any address (interface failover, DHCP renewal) record
// that address as another way to reach the peer. The established connection,
// if any, is left completely alone.
func (p *peerConns) ensure(addr, name string) {
	if !lan.ValidName(name) {
		// Defense in depth: a corrupted-name hello must never create a
		// peer entry (tray ghosts), no matter which path delivered it.
		p.log.Warn("ignoring peer with invalid name", "addr", addr, "name", name)
		return
	}
	h := hostOnly(addr)
	p.mu.Lock()
	pc, ok := p.pcs[name]
	if !ok {
		if strings.HasPrefix(name, lan.StaticPrefix) {
			// config read after a hello: a name-backed peer already
			// reaches this host; a static twin would only duplicate it
			for _, o := range p.pcs {
				if strings.HasPrefix(o.name, lan.StaticPrefix) {
					continue
				}
				o.mu.Lock()
				covered := hostOnly(o.addrs[0]) == h
				o.mu.Unlock()
				if covered {
					p.mu.Unlock()
					return
				}
			}
		} else {
			// One machine = one peer, keyed by NAME — but a machine may
			// greet under several names over its lifetime (renamed config,
			// a process booted with the default name, a corrupted name
			// field: observed as 5 tray rows all pointing at one mac).
			// Any older entry on this host — static twin or stale name —
			// retires in favour of the freshest greeting.
			for _, o := range p.pcs {
				if o.name == name {
					continue
				}
				o.mu.Lock()
				covered := strings.HasPrefix(o.name, lan.StaticPrefix) &&
					strings.TrimPrefix(o.name, lan.StaticPrefix) == h
				if !covered {
					for _, a := range o.addrs {
						if hostOnly(a) == h {
							covered = true
							break
						}
					}
				}
				o.mu.Unlock()
				if covered {
					delete(p.pcs, o.name)
					o.shutdown()
				}
			}
		}
		pc = &peerConn{addrs: []string{addr}, name: name, pc: p, stop: make(chan struct{})}
		p.pcs[name] = pc
		p.log.Info("peer entry created", "addr", addr, "name", name)
		p.mu.Unlock()
		go pc.run()
		return
	}
	p.mu.Unlock()
	pc.mu.Lock()
	// newest address moves to the front: it wins the next redial, but the
	// others stay as fallbacks — a dual-homed peer is reachable whichever
	// path is alive, not only whichever hello arrived last.
	out := make([]string, 0, len(pc.addrs)+1)
	out = append(out, addr)
	for _, a := range pc.addrs {
		if a != addr {
			out = append(out, a)
		}
	}
	pc.addrs = out
	pc.mu.Unlock()
}

func hostOnly(addr string) string {
	h, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return h
}

// peerStatus is a point-in-time view of one configured peer.
type peerStatus struct {
	Addr      string
	Name      string
	Connected bool
}

func (p *peerConns) snapshot() []peerStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]peerStatus, 0, len(p.pcs))
	for _, pc := range p.pcs {
		pc.mu.Lock()
		out = append(out, peerStatus{Addr: pc.addrs[0], Name: pc.name, Connected: pc.c != nil})
		pc.mu.Unlock()
	}
	return out
}

// targets returns every address ever seen for this peer, newest first. All
// of them are tried on each reconnect round: on a dual-homed peer one path may
// be dead while the other is fine, and only hellos tell us which one is
// currently speaking — hellos are not required for a path to be usable.
func (pc *peerConn) targets() []string {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return append([]string(nil), pc.addrs...)
}

func (pc *peerConn) run() {
	tries := 0
	var lastLog time.Time
	for {
		select {
		case <-pc.stop:
			return
		default:
		}
		var (
			c    *lan.Conn
			addr string
			err  error
		)
		for _, a := range pc.targets() {
			c, err = lan.Dial(a, pc.pc.psk, 300*time.Millisecond)
			if err == nil {
				addr = a
				break
			}
		}
		if err != nil {
			// Dial every millisecond: on a LAN a refused port answers RST
			// instantly, so this is one 74-byte SYN per attempt — nothing a
			// switch will notice. Log at most every 5s so the file survives.
			if tries == 0 || time.Since(lastLog) > 5*time.Second {
				pc.pc.log.Info("peer dial failed; retrying", "addrs", pc.targets(), "name", pc.name, "err", err)
				lastLog = time.Now()
			}
			tries++
			select {
			case <-pc.stop:
				return
			case <-time.After(time.Millisecond):
				continue
			}
		}
		tries = 0
		c.OnBad = func(err error) {
			pc.pc.log.Warn("dropped junk frame", "name", pc.name, "err", err)
		}
		pc.mu.Lock()
		pc.c = c
		pc.mu.Unlock()
		pc.pc.log.Info("peer connected", "addr", addr, "name", pc.name)
		_ = c.Write(&lan.Frame{Type: lan.TypeHello, Name: pc.name})
		go pc.beat(c)
		pc.readLoop(c)
		pc.mu.Lock()
		pc.c = nil
		pc.mu.Unlock()
		_ = c.Close()
		// Link died: hammer the dial path immediately (see above).
		select {
		case <-pc.stop:
			return
		case <-time.After(time.Millisecond):
		}
	}
}

// beat probes the live connection every 10s. A silent peer closes the read
// deadline (45s in lan.Conn): dual-homed failover and flaky APs used to leave
// "online" half-open sockets that swallowed gives forever without a single
// log line — exactly the "1/1 online but nothing switches" failure.
func (pc *peerConn) beat(c *lan.Conn) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-pc.stop:
			return
		case <-t.C:
			if pc.conn() != c {
				return // superseded by a newer connection
			}
			if err := c.Write(&lan.Frame{Type: lan.TypePing}); err != nil {
				_ = c.Close() // unblock our own readLoop now, not at deadline
				return
			}
		}
	}
}

func (pc *peerConn) conn() *lan.Conn {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.c
}

func (pc *peerConn) readLoop(c *lan.Conn) {
	for {
		f, err := c.Read()
		if err != nil {
			// Junk no longer reaches here: bad frames are dropped inside
			// lan.Conn (see OnBad). Anything that ends this loop is a real
			// transport event.
			if err == io.EOF {
				pc.pc.log.Info("peer closed connection", "name", pc.name)
			} else {
				pc.pc.log.Info("peer link closed", "name", pc.name, "err", err)
			}
			return
		}
		pc.pc.onFrame(c, f)
	}
}

func (pc *peerConn) shutdown() {
	pc.once.Do(func() { close(pc.stop) })
	pc.mu.Lock()
	if pc.c != nil {
		_ = pc.c.Close()
	}
	pc.mu.Unlock()
}

// serveConn runs the read loop for an accepted (inbound) connection. Inbound
// conns are registered for broadcast use: with two NICs per machine a path can
// be alive only in one direction, and a give must go out whichever socket
// still works — not only the one we happened to dial.
func (p *peerConns) serveConn(c *lan.Conn) {
	p.mu.Lock()
	p.inb[c] = struct{}{}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.inb, c)
		p.mu.Unlock()
		_ = c.Close()
	}()
	c.OnBad = func(err error) {
		p.log.Warn("dropped junk frame", "addr", c.RemoteAddr(), "err", err)
	}
	for {
		f, err := c.Read()
		if err != nil {
			return
		}
		p.onFrame(c, f)
	}
}

// broadcast writes f to every live connection — outbound and inbound — and
// returns how many writes succeeded. Duplicate delivery to the same peer
// (both directions alive) is harmless: replies flow back on the arrival
// socket and the requester keeps only the first response per nonce.
func (p *peerConns) broadcast(f *lan.Frame) int {
	p.mu.Lock()
	pcs := make([]*peerConn, 0, len(p.pcs))
	for _, pc := range p.pcs {
		pcs = append(pcs, pc)
	}
	inb := make([]*lan.Conn, 0, len(p.inb))
	for c := range p.inb {
		inb = append(inb, c)
	}
	p.mu.Unlock()
	n := 0
	for _, pc := range pcs {
		pc.mu.Lock()
		c := pc.c
		pc.mu.Unlock()
		if c == nil {
			continue
		}
		if err := c.Write(f); err == nil {
			n++
		}
	}
	for _, c := range inb {
		if err := c.Write(f); err == nil {
			n++
		}
	}
	return n
}

func (p *peerConns) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for addr, pc := range p.pcs {
		pc.shutdown()
		delete(p.pcs, addr)
	}
}
