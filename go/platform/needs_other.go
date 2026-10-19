//go:build !windows && !linux && !darwin

package platform

// WatchMemoryPressure has no binding on this system.
func WatchMemoryPressure() (*Notice, error) { return nil, errNoNotice }

// WatchPowerSaving has no binding on this system.
func WatchPowerSaving() (*Notice, error) { return nil, errNoNotice }
