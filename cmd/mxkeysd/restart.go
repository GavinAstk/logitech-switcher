package main

import (
	"os"
	"strconv"
	"time"
)

// Self-restart on a wedged device layer. The node guard times out on HID
// write calls that hang forever in the kernel (BLE links half-dead), but
// the hung syscalls and their handles cannot be reclaimed from user space —
// once the write path stacks up its timeout budget (see guard.wedged), the
// only reliable recovery is a fresh process (the exact recovery users
// performed by hand repeatedly on 2026-12-05). To stop a broken radio from
// causing an infinite restart loop, the generation counter rides through
// restarts via the environment, and the budget resets after the machine
// has run clean for hours.
const (
	restartBudget   = 5
	restartResetAge = 6 * time.Hour
)

// restartGen is the current self-restart generation (0 = user-launched).
// A generation stamped older than restartResetAge counts as 0: the link
// ran healthy for hours before this wedge, so this is a fresh problem,
// not a restart storm.
func restartGen() int {
	gen, err := strconv.Atoi(os.Getenv("MXKEYSD_RESTART_GEN"))
	if err != nil || gen < 0 {
		return 0
	}
	ts, err := strconv.ParseInt(os.Getenv("MXKEYSD_RESTART_TS"), 10, 64)
	if err != nil || time.Since(time.Unix(ts, 0)) > restartResetAge {
		return 0
	}
	return gen
}

// restartEnv is the parent environment plus the next generation stamp.
func restartEnv(gen int) []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if len(kv) > 19 && (kv[:19] == "MXKEYSD_RESTART_GEN" || kv[:19] == "MXKEYSD_RESTART_TS") {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"MXKEYSD_RESTART_GEN="+strconv.Itoa(gen),
		"MXKEYSD_RESTART_TS="+strconv.FormatInt(time.Now().Unix(), 10))
}
