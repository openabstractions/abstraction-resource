//go:build windows

package platform

import "testing"

// Both system-need watchers register with the operating system, answer
// whether their need stands, and stop cleanly; neither runs a timer.
func TestSystemNeedWatchersRegisterAndStop(t *testing.T) {
	for name, watch := range map[string]func() (*Notice, error){"memory": WatchMemoryPressure, "power": WatchPowerSaving} {
		notice, err := watch()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		notice.Standing()
		notice.Stop()
		if notice.Standing() {
			t.Fatalf("%s: a stopped watch reports its need standing", name)
		}
	}
}
