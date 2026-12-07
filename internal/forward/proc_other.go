//go:build !linux

package forward

// IsForward cannot tell whose process a pid is without /proc, so it says no and nothing is
// stopped on the strength of a recorded pid alone.
func IsForward(pid, port int) bool { return false }

// Holders cannot be listed without /proc.
func Holders(port int) []Holder { return nil }
