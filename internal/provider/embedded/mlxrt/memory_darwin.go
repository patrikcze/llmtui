//go:build darwin

package mlxrt

import "golang.org/x/sys/unix"

func defaultReadSystemMemory() systemMemorySnapshot {
	total, _ := unix.SysctlUint64("hw.memsize")
	level, _ := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	return systemMemorySnapshot{
		TotalBytes:    total,
		PressureLevel: level,
	}
}
