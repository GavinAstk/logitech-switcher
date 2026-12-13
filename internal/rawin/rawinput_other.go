//go:build !windows

package rawin

import "errors"

// Start is unavailable outside Windows (RawInput is a Win32 API).
func Start(vid, pid uint16, onActivity func()) error {
	return errors.New("rawin: RawInput requires windows")
}
