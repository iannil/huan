//go:build !linux && !darwin

package snapshot

// Unsupported platforms never grant the lock, so incremental builds are disabled.
func lockFile(string) (func(), bool, error) { return nil, false, nil }
