//go:build !windows

package children

// Elsewhere a child is not left running in the same way, and MikkiLens does
// not run there anyway.
func adopt(int) error { return nil }

// Sweep does nothing off Windows.
func Sweep(string) int { return 0 }
