//go:build windows

package hidpp

// TCCRequest has no Windows analogue (no Input Monitoring gate).
func TCCRequest() bool { return true }
