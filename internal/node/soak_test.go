package node

import (
	"fmt"
	"testing"
	"time"

	"github.com/GavinAstk/logitech-switcher/internal/config"
)

// Pure-communication soak: fake keyboards (no HID), real TCP + PSK +
// arbitration, rapid back-and-forth — the fast isolation path the user
// asked for: failures here are protocol/arbitration/logic, never the
// physical BLE/HID layer. Topology mirrors production: A = trackpad host
// (prio 100), B = gaming mouse (prio 50). Cycle: B takes (after the
// cooldown), A takes back (after the cooldown). Every cycle asserts the
// token moved AND both presence views converge: a lost give, a stuck
// kbHere, or a diverged view fails immediately with the cycle number.
func TestCommsSoakRapidSwitching(t *testing.T) {
	c := newCluster(t, config.TriggerTrackpad, config.TriggerMouse)
	const cycles = 30
	for i := range cycles {
		time.Sleep(130 * time.Millisecond) // cooldown(100ms) since last switch
		c.b.TriggerSample(time.Now())
		if err := settle(c, 1, 3*time.Second); err != nil {
			t.Fatalf("cycle %d give->B: %v", i, err)
		}
		time.Sleep(130 * time.Millisecond) // cooldown since B's arrival
		c.a.TriggerSample(time.Now())
		if err := settle(c, 0, 3*time.Second); err != nil {
			t.Fatalf("cycle %d give->A: %v", i, err)
		}
	}
}

// settle waits until the shared token sits on `want` AND both nodes'
// presence views agree on it.
func settle(c *cluster, want int, dur time.Duration) error {
	deadline := time.Now().Add(dur)
	for {
		if at(c.s)() == want {
			holder, other := c.a, c.b
			if want == 1 {
				holder, other = c.b, c.a
			}
			vd := time.Now().Add(2 * time.Second)
			for {
				if holder.KBHere() && !other.KBHere() {
					return nil
				}
				if time.Now().After(vd) {
					return fmt.Errorf("token on %d but views diverged (holder=%v other=%v)", want, holder.KBHere(), other.KBHere())
				}
				time.Sleep(15 * time.Millisecond)
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("token stuck at %d", at(c.s)())
		}
		time.Sleep(15 * time.Millisecond)
	}
}
