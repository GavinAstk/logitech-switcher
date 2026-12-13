package lan

import (
	"log/slog"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"time"
)

// Peer is a discovered cluster member reachable for TCP commands.
type Peer struct {
	Name string
	Addr string // host:port for TCP commands
	Chan int    // 0-based Easy-Switch channel, -1 unknown
	Prio int    // trigger priority of its input device
	Seen time.Time
}

// StaticPrefix marks config-provided peers dialed blind by address; when a
// hello later reveals the machine behind such an address, the node retires
// the static entry so one machine stays one peer.
const StaticPrefix = "static:"

// Discovery maintains the peer table from multicast hello frames. Announces
// are one-way self-advertisements (O(N) total traffic, never a reply); a
// one-shot "who" query accelerates first contact at startup. UDP is best
// effort by design: with static peers the TCP command plane works without it.
type Discovery struct {
	log   *slog.Logger
	psk   []byte
	mcast *net.UDPAddr // multicast group
	tcp   int          // our TCP port

	mu       sync.Mutex
	self     Frame            // hello template: Name/Chan/Trig
	peers    map[string]*Peer // keyed by name
	pending  map[string]bool  // names already handed to onNewPeer
	junkSeen map[string]bool  // sources of rejected hellos (rate-limit)
	exp      time.Duration

	pconn *net.UDPConn
	done  chan struct{}
	wg    sync.WaitGroup
}

func NewDiscovery(log *slog.Logger, psk []byte, selfName string, selfPrio, selfChan, mcastPort, tcpPort int, group string) (*Discovery, error) {
	ip := net.ParseIP(group)
	if ip == nil {
		return nil, net.ErrClosed
	}
	pconn, err := net.ListenMulticastUDP("udp", nil, &net.UDPAddr{IP: ip, Port: mcastPort})
	if err != nil {
		return nil, err
	}
	// Go binds multicast sockets with IP_MULTICAST_LOOP=0; without loopback
	// two daemons on one host (tests, dev boxes) never see each other's
	// hellos. Real LAN delivery is unaffected either way.
	setMulticastLoop(pconn)
	return &Discovery{
		log:      log,
		psk:      psk,
		mcast:    &net.UDPAddr{IP: ip, Port: mcastPort},
		tcp:      tcpPort,
		self:     Frame{Type: TypeHello, Name: selfName, Chan: selfChan, Trig: selfPrio, Tcp: tcpPort},
		exp:      90 * time.Second,
		peers:    map[string]*Peer{},
		pending:  map[string]bool{},
		done:     make(chan struct{}),
		pconn:    pconn,
		junkSeen: map[string]bool{},
	}, nil
}

// Start begins periodic self-announcement and ingest. onNewPeer fires once
// per newly seen peer so the node can open an authenticated TCP connection.
func (d *Discovery) Start(onNewPeer func(addr, name string)) {
	d.wg.Add(2)
	go d.ingest(onNewPeer)
	go d.announceLoop()
}

func (d *Discovery) announceLoop() {
	defer d.wg.Done()
	// Startup burst (6 frames over ~5s) so mutual discovery completes in
	// seconds; then a low-frequency trickle with jitter so co-restarted
	// hosts never phase-lock their announces.
	for i := range 6 {
		// At login the app can beat route/DHCP convergence: sends fail with
		// ENHOSTUNDRY for a few seconds, then succeed on their own. Space
		// the burst widely enough that it doubles as the route wait.
		d.send(d.hello())
		d.send(whoFrame(d.self.Name))
		select {
		case <-d.done:
			return
		case <-time.After(time.Duration(1+i) * time.Second):
		}
	}
	for {
		wait := 15*time.Second + time.Duration(rand.IntN(6e9))*time.Microsecond
		select {
		case <-d.done:
			return
		case <-time.After(wait):
			d.send(d.hello())
		}
	}
}

func (d *Discovery) hello() Frame {
	d.mu.Lock()
	f := d.self
	d.mu.Unlock()
	f.Ts = time.Now().UnixMilli()
	return f
}

func whoFrame(name string) Frame {
	return Frame{Type: TypeWho, Name: name, Ts: time.Now().UnixMilli()}
}

func (d *Discovery) send(f Frame) {
	if err := d.writeTo(&f, d.mcast); err != nil {
		d.log.Warn("announce failed", "err", err)
	}
}

func (d *Discovery) writeTo(f *Frame, to net.Addr) error {
	b, err := Encode(f, d.psk)
	if err != nil {
		return err
	}
	_, err = d.pconn.WriteTo(b, to)
	return err
}

func (d *Discovery) ingest(onNewPeer func(addr, name string)) {
	defer d.wg.Done()
	buf := make([]byte, MaxFrameLen)
	for {
		select {
		case <-d.done:
			return
		default:
		}
		_ = d.pconn.SetReadDeadline(time.Now().Add(10 * time.Second))
		n, from, err := d.pconn.ReadFrom(buf)
		if err != nil {
			continue // read deadline is routine
		}
		f, err := decodeFrame(buf[:n], d.psk)
		if err != nil {
			continue // unauthenticated junk: ignore silently
		}
		switch f.Type {
		case TypeHello:
			if f.Name == "" || f.Name == d.self.Name {
				continue
			}
			if !ValidName(f.Name) {
				// Some process on the LAN shares our psk but greets with
				// a corrupted name field (observed on win: rows named
				// "\x00\x00\x00", "\x01\x00\x03"). Log the source so the
				// culprit can be identified, rate-limited by name.
				key := from.String()
				d.mu.Lock()
				fresh := !d.junkSeen[key]
				if fresh {
					d.junkSeen[key] = true
				}
				d.mu.Unlock()
				if fresh {
					d.log.Warn("hello with invalid name rejected", "from", from.String(), "name", f.Name)
				}
				continue
			}
			host, _, _ := net.SplitHostPort(from.String())
			// The peer announces its own TCP port; only legacy frames that
			// omit it fall back to our configured default.
			port := d.tcp
			if f.Tcp > 0 {
				port = f.Tcp
			}
			tcpAddr := net.JoinHostPort(host, strconv.Itoa(port))
			d.mu.Lock()
			p, known := d.peers[f.Name]
			if !known {
				p = &Peer{Name: f.Name, Addr: tcpAddr}
				d.peers[f.Name] = p
			}
			// A known name re-announcing from a DIFFERENT address (DHCP
			// renewal, interface failover) must re-key the TCP dial target:
			// update Addr and re-fire onNewPeer so the node dials the live
			// address instead of hammering a dead one forever.
			moved := known && p.Addr != tcpAddr
			if moved {
				p.Addr = tcpAddr
			}
			p.Chan, p.Prio, p.Seen = f.Chan, f.Trig, time.Now()
			fresh := !d.pending[f.Name] || moved
			if fresh {
				d.pending[f.Name] = true
			}
			d.mu.Unlock()
			if fresh && onNewPeer != nil {
				go onNewPeer(tcpAddr, f.Name)
			}
		case TypeWho:
			// Newcomer asking: answer UNICAST to its source address, never
			// multicast-reply (SSDP M-SEARCH discipline).
			h := d.hello()
			_ = d.writeTo(&h, from)
		}
	}
}

func decodeFrame(packet []byte, psk []byte) (*Frame, error) {
	return Decode(packet, psk)
}

// Peers returns a snapshot, dropping entries unseen for exp.
func (d *Discovery) Peers() []Peer {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	out := make([]Peer, 0, len(d.peers))
	for name, p := range d.peers {
		if now.Sub(p.Seen) > d.exp {
			delete(d.peers, name)
			delete(d.pending, name)
			continue
		}
		cp := *p
		out = append(out, cp)
	}
	return out
}

// SetChan updates our announced channel after autodetect.
func (d *Discovery) SetChan(ch int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.self.Chan = ch
}

// StaticPeer merges a manually configured peer (VLAN fallback where multicast
// is dead) and hands it to onNewPeer immediately if new.
func (d *Discovery) StaticPeer(host string, port int, onNewPeer func(addr, name string)) {
	key := StaticPrefix + host
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	d.mu.Lock()
	_, known := d.peers[key]
	if !known {
		d.peers[key] = &Peer{Name: key, Addr: addr, Chan: -1, Seen: time.Now()}
		d.pending[key] = true
	}
	d.mu.Unlock()
	if !known && onNewPeer != nil {
		onNewPeer(addr, key)
	}
}

func (d *Discovery) Close() error {
	close(d.done)
	err := d.pconn.Close()
	d.wg.Wait()
	return err
}

// ValidName reports whether s can be a real peer name: control characters
// or NULs arrive when a peer's config name field is corrupted (observed on
// win: tray rows named "\x00\x00\x00" piled up into five "mac" ghosts).
// A sane name is printable; reject anything else outright.
func ValidName(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}
