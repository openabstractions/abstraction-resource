//go:build linux || darwin

package platform

import (
	"errors"
	"os"
	"runtime"
	"testing"
)

// The memory notice registers with the kernel, answers whether its need
// stands, and stops cleanly; a kernel without one answers errNoNotice.
func TestMemoryNoticeRegistersAndStops(t *testing.T) {
	notice, err := WatchMemoryPressure()
	if errors.Is(err, errNoNotice) {
		t.Logf("no memory notice here: %v", err)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("memory need standing now: %t", notice.Standing())
	notice.Stop()
	if notice.Standing() {
		t.Fatal("a stopped watch reports its need standing")
	}
}

// The power-saving notice registers where the system offers one, answers
// whether power saving stands, and stops cleanly; elsewhere it answers
// errNoNotice.
func TestPowerSavingNoticeRegistersAndStops(t *testing.T) {
	notice, err := WatchPowerSaving()
	if errors.Is(err, errNoNotice) {
		t.Logf("no power-saving notice here: %v", err)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("power saving standing now: %t", notice.Standing())
	notice.Stop()
	if notice.Standing() {
		t.Fatal("a stopped watch reports power saving standing")
	}
}

// Under real memory pressure the notice fires. It runs only when
// OA_REAL_MEMORY_PRESSURE is set, while something else raises the pressure
// (macOS: memory_pressure -l warn), and waits for the notice as long as the
// test may run.
func TestMemoryNoticeFiresUnderRealPressure(t *testing.T) {
	if os.Getenv("OA_REAL_MEMORY_PRESSURE") == "" {
		t.Skip("set OA_REAL_MEMORY_PRESSURE and raise the pressure to run")
	}
	// The kernel tells processes of some size; a model-holding process is
	// one, and this test holds memory to stand in for it.
	ballast := make([]byte, 256<<20)
	for i := 0; i < len(ballast); i += 4096 {
		ballast[i] = 1
	}
	notice, err := WatchMemoryPressure()
	if err != nil {
		t.Fatal(err)
	}
	defer notice.Stop()
	t.Log("watching; raise the pressure now")
	<-notice.C
	t.Logf("notice fired; standing now: %t", notice.Standing())
	runtime.KeepAlive(ballast)
}
