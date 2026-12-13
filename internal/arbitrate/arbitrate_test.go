package arbitrate

import (
	"testing"
	"time"
)

func TestEdgeState(t *testing.T) {
	t0 := time.Now()
	var s EdgeState
	if !s.Sample(t0) {
		t.Fatal("first-ever activity must fire an edge")
	}
	if s.Sample(t0.Add(100 * time.Millisecond)) {
		t.Fatal("activity within IdleGap must not re-fire")
	}
	if s.Sample(t0.Add(999 * time.Millisecond)) {
		t.Fatal("activity just below IdleGap must not fire")
	}
	// Last is now t0+999ms; the next edge needs IdleGap after *that*.
	if !s.Sample(t0.Add(999*time.Millisecond + IdleGap)) {
		t.Fatal("activity after IdleGap must fire")
	}
	s.Reset()
	if !s.Sample(t0) {
		t.Fatal("after Reset the next activity must fire")
	}
}

func TestDecide(t *testing.T) {
	const g102, pad = 50, 100
	never := time.Hour
	for _, tc := range []struct {
		name         string
		hasKB        bool
		reqP, localP int
		sinceEdge    time.Duration
		sinceSwitch  time.Duration
		want         Decision
	}{
		{"no keyboard", false, pad, g102, never, never, RejectNotHolding},
		{"trackpad outranks holder g102 immediately", true, pad, g102, 0, 0, Ack},
		{"equal prio yields only after windows", true, pad, pad, 2 * time.Second, never, Ack},
		{"g102 after pad quiet", true, g102, pad, 2 * time.Second, never, Ack},
		{"g102 vs fresh pad intent", true, g102, pad, 500 * time.Millisecond, never, RejectLocalRecent},
		{"equal prio fresh intent", true, pad, pad, 500 * time.Millisecond, never, RejectLocalRecent},
		{"cooldown blocks lower prio", true, g102, pad, 5 * time.Second, time.Second, RejectCooldown},
		{"trackpad ignores cooldown", true, pad, g102, 0, time.Second, Ack},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Decide(tc.hasKB, tc.reqP, tc.localP, tc.sinceEdge, tc.sinceSwitch); got != tc.want {
				t.Fatalf("Decide = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestShouldRequest(t *testing.T) {
	if !ShouldRequest(time.Second, 100, 50) {
		t.Fatal("higher-prio edge must request during cooldown")
	}
	if ShouldRequest(time.Second, 50, 100) {
		t.Fatal("lower-prio edge inside cooldown must stay silent")
	}
	if !ShouldRequest(Cooldown, 50, 50) {
		t.Fatal("equal prio must request after cooldown")
	}
	if ShouldRequest(time.Second, 50, PassiveSwitchPrio) {
		t.Fatal("passive manual switch must suppress all local edges briefly")
	}
}
