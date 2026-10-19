package platform

import (
	"fmt"
	"slices"
	"sync"
	"syscall"
	"testing"
)

// fakePower stands in for the platform's power request API and records each
// call in order.
type fakePower struct {
	mu    sync.Mutex
	calls []string
	next  syscall.Handle
}

func (f *fakePower) create(reason string) (syscall.Handle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	f.calls = append(f.calls, "create "+reason)
	return f.next, nil
}

func (f *fakePower) set(h syscall.Handle, kind uintptr) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("set %d %s", h, requestName(kind)))
	return nil
}

func (f *fakePower) clear(h syscall.Handle, kind uintptr) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("clear %d %s", h, requestName(kind)))
}

func (f *fakePower) close(h syscall.Handle) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("close %d", h))
}

func requestName(kind uintptr) string {
	switch kind {
	case powerDisplayRequired:
		return "display"
	case powerSystemRequired:
		return "system"
	}
	return fmt.Sprint(kind)
}

func withFakePower(t *testing.T) *fakePower {
	t.Helper()
	fake := &fakePower{}
	saved := power
	power = fake
	t.Cleanup(func() { power = saved })
	return fake
}

// RES-A1, RES-G5: a wake lease's hold, GPU work's included, asks only for
// the system-required request, so the display may turn off and lock.
func TestTheWakeHoldAsksOnlyForTheSystemRequest(t *testing.T) {
	fake := withFakePower(t)
	held, err := KeepAwake("openabstractions", "1 system wake lease(s) of abstraction.resource")
	if err != nil {
		t.Fatal(err)
	}
	held()
	if want := []string{"create openabstractions: 1 system wake lease(s) of abstraction.resource", "set 1 system", "clear 1 system", "close 1"}; !slices.Equal(fake.calls, want) {
		t.Fatalf("a wake hold made %q, want %q", fake.calls, want)
	}
}
