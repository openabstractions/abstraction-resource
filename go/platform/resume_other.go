//go:build !windows

package platform

// WatchResume has no platform suspend/resume notification here; a call the
// computer sleeps through is not cut by this provider on these systems.
func WatchResume() (<-chan struct{}, func(), error) {
	return nil, func() {}, nil
}
