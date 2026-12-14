//go:build !linux

package framework

// checkQEMUProcessSupport accepts every system: other systems signal the
// guest by its numeric pid, and that path is not verified here.
func checkQEMUProcessSupport() error { return nil }
