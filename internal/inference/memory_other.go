//go:build !darwin && !linux

package inference

// PhysicalMemory returns 0 because ds4 does not run on this platform.
func PhysicalMemory() uint64 { return 0 }
