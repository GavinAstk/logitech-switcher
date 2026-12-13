// Package arbitrate holds the platform-independent decision logic. Pure
// functions over injected time; no I/O. Every timing rule of the system lives
// here so it is unit-testable without hardware or network.
package arbitrate

import "time"

const (
	// IdleGap is how long a trigger source must have been silent before its
	// next activity counts as an edge. Fire-on-edge means continuous game
	// mouse movement produces exactly one trigger.
	IdleGap = time.Second
	// LockWindow is how long a host's own recent trigger edge protects the
	// keyboard against lower-priority requests (the user is clearly here).
	LockWindow = 1500 * time.Millisecond
	// Cooldown suppresses re-requests and yields shortly after any observed
	// switch, absorbing the trailing input of the device we just switched.
	// Sized so a deliberate hand-back (reach over, one wiggle) is only
	// briefly delayed — the requester auto-retries while its trigger stays
	// hot, so this window is a delay bound, not a lost request.
	Cooldown = 1500 * time.Millisecond
	// ConfirmWindow is how long the requester waits for the keyboard to
	// appear in its local enumeration after an ack.
	ConfirmWindow = 8 * time.Second
	// PassiveSwitchPrio is attributed to a keyboard appearance we did not
	// request (manual Easy-Switch press): suppresses all local edges during
	// Cooldown.
	PassiveSwitchPrio = 1 << 30
)

// EdgeState converts a stream of "trigger device is active (with non-zero
// displacement/button)" samples into idle→active edges. Callers must filter
// zero-delta reports (locked game cursors) before calling: they must NOT
// refresh Last, or a game streaming zero-moves forever would block real
// edges.
type EdgeState struct {
	Last time.Time
	Idle time.Duration // 0 = package IdleGap
}

// Sample records one real-activity sample and reports whether it is an edge.
func (s *EdgeState) Sample(now time.Time) bool {
	gap := s.Idle
	if gap == 0 {
		gap = IdleGap
	}
	fire := s.Last.IsZero() || now.Sub(s.Last) >= gap
	s.Last = now
	return fire
}

// Reset forgets recency (e.g. after a confirmed switch to this host).
func (s *EdgeState) Reset() { s.Last = time.Time{} }

// Decision is the owner-side verdict for a give? request.
type Decision uint8

const (
	Ack Decision = iota
	RejectNotHolding
	RejectCooldown
	RejectLocalRecent
)

func (d Decision) String() string {
	switch d {
	case Ack:
		return "ack"
	case RejectNotHolding:
		return "not-holding"
	case RejectCooldown:
		return "cooldown"
	case RejectLocalRecent:
		return "local-recent"
	}
	return "unknown"
}

// Vars carries the timing windows so node code can inject shrunken values in
// tests without sleeping real time.
type Vars struct {
	Idle       time.Duration
	LockWindow time.Duration
	Cooldown   time.Duration
}

// DefaultVars uses the package constants.
func DefaultVars() Vars { return Vars{Idle: IdleGap, LockWindow: LockWindow, Cooldown: Cooldown} }

// Decide is the holder's answer to "give me the keyboard".
//
// A strictly higher-priority request (trackpad over G102) always wins: the
// user touching the trackpad is an unambiguous intent, and the asymmetry
// keeps the G102 side from ever bouncing the keyboard back mid-use. Equal or
// lower priority loses against local recency and against a switch that just
// happened.
func Decide(hasKB bool, reqPrio, localTrigPrio int, sinceLocalEdge, sinceSwitch time.Duration) Decision {
	return DecideV(DefaultVars(), hasKB, reqPrio, localTrigPrio, sinceLocalEdge, sinceSwitch)
}

// DecideV is Decide with injectable windows.
func DecideV(v Vars, hasKB bool, reqPrio, localTrigPrio int, sinceLocalEdge, sinceSwitch time.Duration) Decision {
	if !hasKB {
		return RejectNotHolding
	}
	if reqPrio > localTrigPrio {
		return Ack
	}
	if sinceSwitch < v.Cooldown {
		return RejectCooldown
	}
	if sinceLocalEdge < v.LockWindow {
		return RejectLocalRecent
	}
	return Ack
}

// ShouldRequest gates a local edge before it is turned into a give? fan-out.
// A request whose own trigger outranks the last switch (e.g. trackpad edge
// right after a G102 caused a switch) is immediate; everything else waits
// out Cooldown.
func ShouldRequest(sinceSwitch time.Duration, localPrio, lastSwitchPrio int) bool {
	return ShouldRequestV(DefaultVars(), sinceSwitch, localPrio, lastSwitchPrio)
}

// ShouldRequestV is ShouldRequest with injectable windows.
func ShouldRequestV(v Vars, sinceSwitch time.Duration, localPrio, lastSwitchPrio int) bool {
	if localPrio > lastSwitchPrio {
		return true
	}
	return sinceSwitch >= v.Cooldown
}
