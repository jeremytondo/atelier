//go:build !darwin

package vm

// VMs need macOS, so nothing here asks.
func hostMemoryMB() int { return 0 }
