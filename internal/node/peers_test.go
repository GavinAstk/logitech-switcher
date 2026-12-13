package node

import (
	"io"
	"log/slog"
	"net"
	"testing"

	"github.com/GavinAstk/logitech-switcher/internal/lan"
)

// One machine, many addresses: dual-homed peers (wired + Wi-Fi) re-announce
// from different IPs constantly. Identity is the NAME: ensure must collapse
// them into a single entry and re-key the dial target in place — a live
// connection to the old IP is never torn down by a hello from the new one.
func TestPeerIdentityIsNameNotAddress(t *testing.T) {
	// Both ports are closed: the connect loops never establish, but the
	// bookkeeping under test (one live loop per NAME) is observable.
	p := newPeerConns(slog.New(slog.NewTextHandler(io.Discard, nil)), []byte("psk"), nil)
	p.ensure("127.0.0.1:9", "mac")
	p.ensure("127.0.0.1:9", "mac") // idempotent on same addr

	snap := p.snapshot()
	if len(snap) != 1 {
		t.Fatalf("duplicate ensure created %d entries", len(snap))
	}

	// Same name, second interface: must merge, not duplicate, and the next
	// redial must target the newest address.
	p.ensure("127.0.0.2:9", "mac")
	snap = p.snapshot()
	if len(snap) != 1 {
		t.Fatalf("second address duplicated the peer: %+v", snap)
	}
	if snap[0].Addr != "127.0.0.2:9" {
		t.Fatalf("dial target not re-keyed: %+v", snap)
	}
	p.closeAll()
}

// A config-provided static peer (dialed blind by address) and the same
// machine later revealed by a hello must be ONE peer — in either arrival
// order. Two rows for one machine was the "static:192.168.1.40 + GobLin"
// tray duplication.
func TestStaticPeerCollapsesIntoNamedPeer(t *testing.T) {
	for _, order := range []string{"static-first", "hello-first"} {
		p := newPeerConns(slog.New(slog.NewTextHandler(io.Discard, nil)), []byte("psk"), nil)
		if order == "static-first" {
			p.ensure("127.0.0.1:9", lan.StaticPrefix+"127.0.0.1")
			p.ensure("127.0.0.1:9", "win")
		} else {
			p.ensure("127.0.0.1:9", "win")
			p.ensure("127.0.0.1:9", lan.StaticPrefix+"127.0.0.1")
		}
		snap := p.snapshot()
		if len(snap) != 1 || snap[0].Name != "win" {
			t.Fatalf("%s: want one peer named win, got %+v", order, snap)
		}
		p.closeAll()
	}
}

// One machine greeting under several names (renamed config, a process
// started with the default name, a corrupted name field) must leave ONE
// peer entry — the freshest name. Win observed five tray rows all pointing
// at the same mac because every name variant kept its own row forever.
func TestSameHostDifferentNamesCollapses(t *testing.T) {
	for _, order := range []struct{ first, second string }{
		{"mac", "mxkeysd"},
		{"mxkeysd", "mac"},
		{"static:127.0.0.1", "mac"},
	} {
		p := newPeerConns(slog.New(slog.NewTextHandler(io.Discard, nil)), []byte("psk"), nil)
		p.ensure("127.0.0.1:9", order.first)
		p.ensure("127.0.0.1:9", order.second)
		snap := p.snapshot()
		if len(snap) != 1 || snap[0].Name != order.second {
			t.Fatalf("%q then %q: want one peer %q, got %+v", order.first, order.second, order.second, snap)
		}
		p.closeAll()
	}
}

// Preferred path dead, fallback alive: a dual-homed peer whose newest hello
// came from a dead interface must still be reachable via the older address.
func TestDialFallsBackToOlderAddress(t *testing.T) {
	live, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	go func() {
		for {
			c, err := live.Accept()
			if err != nil {
				return
			}
			go func() {
				buf := make([]byte, 1024)
				for {
					if _, err := c.Read(buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	p := newPeerConns(slog.New(slog.NewTextHandler(io.Discard, nil)), []byte("psk"), nil)
	defer p.closeAll()
	p.ensure(live.Addr().String(), "dual") // fallback interface, seen first
	p.ensure("127.0.0.1:9", "dual")        // dead interface, seen last → preferred
	wait(t, "connection via fallback address", func() bool {
		snap := p.snapshot()
		return len(snap) == 1 && snap[0].Connected
	})
}
