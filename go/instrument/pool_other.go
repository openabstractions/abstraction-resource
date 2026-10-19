//go:build !windows && !linux && !darwin

package instrument

// machineMemory has no portable reading here; the lease service then works
// from the instrument's own capacity and asks holders when it has none.
func machineMemory() int64 { return 0 }

func machineMemoryAvailable() int64 { return 0 }

func memoryPressure() bool { return false }
