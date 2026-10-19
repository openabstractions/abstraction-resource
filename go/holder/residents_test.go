package holder

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

// Residents answers while another component's load waits for readiness.
func TestResidentsDoesNotWaitForALoadInProgress(t *testing.T) {
	h := newTestHolder(t, &testLeases{})
	if err := h.Ensure(context.Background(), "a", prepare(&testOwned{alive: true, stop: true})); err != nil {
		t.Fatal(err)
	}
	b := &gatedOwned{gate: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- h.Ensure(context.Background(), "b", ownedBy(b)) }()
	defer func() { close(b.gate); <-done }()
	for deadline := time.Now().Add(eventWait(t)); h.get("b").startedOwned() == nil; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("b's load did not start")
		}
	}
	var got []string
	within(t, "Residents", func() { got = h.Residents() })
	if len(got) != 1 || got[0] != "a" {
		t.Fatalf("Residents = %v, want [a]", got)
	}
}

// Loaded reports each loaded component's resource, lease amount, last use
// and unload time (router ResidentModel, models ps): a later use moves the
// last use, the unload time is the last use plus the idle time, and an
// unloaded component leaves the list. Under KeepLoaded there is none.
func TestLoadedReportsAmountLastUseAndUnloadTime(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	h, err := New(Options{Leases: &testLeases{}, Resource: "card:0", Idle: time.Hour, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	if got := h.Loaded(); len(got) != 0 {
		t.Fatalf("Loaded before any load = %+v", got)
	}
	loadedAt := clock()
	for _, name := range []string{"b", "a"} {
		if err := h.Ensure(context.Background(), name, prepare(&testOwned{alive: true, stop: true})); err != nil {
			t.Fatal(err)
		}
	}
	advance(2 * time.Minute)
	if err := h.Ensure(context.Background(), "b", prepare(&testOwned{alive: true, stop: true})); err != nil {
		t.Fatal(err)
	}
	usedAt := clock()
	got := h.Loaded()
	want := []Loaded{
		{Name: "a", Resource: "card:0", Amount: 4096, LastUsed: loadedAt, UnloadAt: loadedAt.Add(time.Hour)},
		{Name: "b", Resource: "card:0", Amount: 4096, LastUsed: usedAt, UnloadAt: usedAt.Add(time.Hour)},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Loaded = %+v, want %+v", got, want)
	}
	if !h.Unload("a", "test") {
		t.Fatal("a did not unload")
	}
	if got := h.Loaded(); len(got) != 1 || got[0].Name != "b" {
		t.Fatalf("Loaded after unload = %+v", got)
	}
	kept, err := New(Options{Leases: &testLeases{}, Resource: "card:0", KeepLoaded: true, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	if err := kept.Ensure(context.Background(), "a", prepare(&testOwned{alive: true, stop: true})); err != nil {
		t.Fatal(err)
	}
	if got := kept.Loaded(); len(got) != 1 || !got[0].UnloadAt.IsZero() {
		t.Fatalf("Loaded under KeepLoaded = %+v, want no unload time", got)
	}
}
