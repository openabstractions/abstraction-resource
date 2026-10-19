//go:build darwin

package instrument

import "golang.org/x/sys/unix"

// machineMemory reads hw.memsize, the kernel's figure for installed memory.
func machineMemory() int64 {
	bytes, err := unix.SysctlUint64("hw.memsize")
	if err != nil || bytes > 1<<62 {
		return 0
	}
	return int64(bytes)
}

// machineMemoryAvailable is 0: the kernel's free page count leaves out the
// file cache it gives back on demand.
func machineMemoryAvailable() int64 { return 0 }

func memoryPressure() bool {
	level, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	const normal = 1
	return err == nil && level > normal
}
