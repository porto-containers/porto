package inference

import "golang.org/x/sys/unix"

// PhysicalMemory returns the machine's memory in bytes, or 0 when it is unknown.
func PhysicalMemory() uint64 {
	value, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return value
}
