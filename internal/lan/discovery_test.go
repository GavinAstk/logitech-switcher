package lan

import (
	"io"
	"log/slog"
	"net"
	"testing"
	"time"
)

// Binary announce over multicast must survive the loopback path two daemons
// on one host actually exercise (SO_REUSEADDR + IP_MULTICAST_LOOP set in
// NewDiscovery for exactly this reason).
func TestDiscoveryHelloLoopback(t *testing.T) {
	psk := []byte("discovery-test-psk")
	const port = 15357
	const group = "239.23.77.1"
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	d1, err := NewDiscovery(log, psk, "host-one", 100, 0, port, 5358, group)
	if err != nil {
		t.Skipf("multicast unavailable: %v", err)
	}
	defer d1.Close()
	d2, err := NewDiscovery(log, psk, "host-two", 50, 1, port, 5359, group)
	if err != nil {
		t.Skipf("multicast unavailable: %v", err)
	}
	defer d2.Close()

	seen := make(chan Peer, 4)
	d2.Start(func(addr, name string) {
		seen <- Peer{Name: name, Addr: addr}
	})
	d1.send(d1.hello())

	select {
	case p := <-seen:
		if p.Name != "host-one" {
			t.Fatalf("wrong peer name: %q", p.Name)
		}
		host, got, err := net.SplitHostPort(p.Addr)
		if err != nil || got != "5358" {
			t.Fatalf("peer announced addr %q (err %v), want tcp port 5358 from hello", p.Addr, err)
		}
		_ = host
	case <-time.After(3 * time.Second):
		t.Fatal("hello never arrived (binary announce broken?)")
	}
}
