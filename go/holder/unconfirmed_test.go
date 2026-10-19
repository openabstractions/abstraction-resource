package holder

import (
	"context"
	"errors"
	"slices"
	"testing"

	res "github.com/openabstractions/abstraction-resource/go/client"
)

// unconfirmedOwned is a tree whose exit was seen but whose descendants were
// not confirmed gone: its own Stop reports true.
type unconfirmedOwned struct{ testOwned }

func (o *unconfirmedOwned) ExitConfirmed() bool { return false }

// RES-L4: a component whose exit is unconfirmed keeps its lease record
// through the sweep, a yield, LoseAll and Close, whatever its own Stop
// reported; the holder owns the rule.
func TestAnUnconfirmedExitKeepsTheLease(t *testing.T) {
	leases := &testLeases{}
	h := newTestHolder(t, leases)
	owned := &unconfirmedOwned{testOwned{alive: true, stop: true}}
	if err := h.Ensure(context.Background(), "tree", func() (Component, error) {
		return Component{Amount: 4096, Start: func(context.Context) (Owned, error) { return owned, nil }}, nil
	}); err != nil {
		t.Fatal(err)
	}
	lease, _ := h.Snapshot("tree")
	owned.mu.Lock()
	owned.alive = false
	owned.mu.Unlock()
	h.sweep()
	if answer, _ := h.Yield(res.YieldRequest{Resource: "card:0", Lease: lease, Amount: 4096}); answer == res.YieldAnswerYielded {
		t.Fatal("an unconfirmed exit yielded")
	}
	if lost := h.LoseAll("reset"); len(lost) != 1 || lost[0].Released {
		t.Fatalf("LoseAll %+v", lost)
	}
	h.Close()
	leases.mu.Lock()
	defer leases.mu.Unlock()
	if slices.Contains(leases.released, lease) {
		t.Fatalf("the lease %s was released: %q", lease, leases.released)
	}
}

type rejectedOwned struct {
	testOwned
	confirmed bool
	ready     int
}

func (*rejectedOwned) PID() int { return 12 }

func (o *rejectedOwned) Ready(context.Context) error {
	o.ready++
	return nil
}

func (o *rejectedOwned) ExitConfirmed() bool { return o.confirmed }

func TestRejectedStartKeepsLeaseAndStaysUnavailableUntilConfirmedExit(t *testing.T) {
	book := &testLeases{}
	leases := &freeLeases{testLeases: book, outcome: res.AcquireFreeOutcomeAcquired}
	h := speculativeHolder(t, leases, nil)
	refusal := errors.New("endpoint handoff failed")
	owned := &rejectedOwned{testOwned: testOwned{alive: true}}
	var starts int
	first := func() (Component, error) {
		return Component{Amount: 4096, Start: func(context.Context) (Owned, error) {
			starts++
			return owned, refusal
		}}, nil
	}
	checkRefusal := func(err error) {
		t.Helper()
		var failure *Failure
		if !errors.As(err, &failure) || failure.Stage != StageStart || !errors.Is(err, refusal) {
			t.Fatalf("start failure lost: %v", err)
		}
	}
	checkRefusal(h.Ensure(t.Context(), "engine", first))
	lease, loaded := h.Snapshot("engine")
	if lease != "lease-1" || loaded || h.PID("engine") != 0 || len(h.Loaded()) != 0 || len(h.Residents()) != 0 {
		t.Fatalf("rejected occurrence is not private: lease %q, loaded %v", lease, loaded)
	}
	checkRefusal(h.Ensure(t.Context(), "engine", first))
	checkRefusal(h.EnsureSpeculative(t.Context(), "engine", first))
	if starts != 1 || owned.ready != 0 || leases.freeCalls() != 0 {
		t.Fatalf("rejected occurrence reused: starts %d, Ready %d, free acquires %d", starts, owned.ready, leases.freeCalls())
	}
	// The root has ended, but the original lease covers the whole tree.
	owned.alive = false
	h.sweep()
	if answer, _ := h.Yield(res.YieldRequest{Resource: "card:0", Lease: lease, Amount: 4096}); answer == res.YieldAnswerYielded {
		t.Fatal("an unconfirmed failed start yielded")
	}
	if lost := h.LoseAll("reset"); len(lost) != 1 || lost[0].Released {
		t.Fatalf("reset released an unconfirmed failed start: %+v", lost)
	}
	if acquired, released := book.counts(); acquired != 1 || released != 0 {
		t.Fatalf("unconfirmed failed start: %d acquired, %d released", acquired, released)
	}

	owned.confirmed = true
	h.sweep()
	h.sweep()
	if gotLease, loaded := h.Snapshot("engine"); gotLease != "" || loaded {
		t.Fatalf("confirmed failed start still retained: lease %q, loaded %v", gotLease, loaded)
	}
	if acquired, released := book.counts(); acquired != 1 || released != 1 {
		t.Fatalf("confirmed failed start: %d acquired, %d released", acquired, released)
	}
	if err := h.Ensure(t.Context(), "engine", prepare(&testOwned{alive: true, stop: true})); err != nil {
		t.Fatal(err)
	}
	if successor, loaded := h.Snapshot("engine"); successor != "lease-2" || !loaded {
		t.Fatalf("successor: lease %q, loaded %v", successor, loaded)
	}
}

func TestStartRefusedBeforeCreatingAnOccurrenceReleasesUnusedLease(t *testing.T) {
	book := &testLeases{}
	h := newTestHolder(t, book)
	t.Cleanup(h.Close)
	refusal := errors.New("program did not start")
	err := h.Ensure(t.Context(), "engine", func() (Component, error) {
		return Component{Amount: 4096, Start: func(context.Context) (Owned, error) { return nil, refusal }}, nil
	})
	var failure *Failure
	if !errors.As(err, &failure) || failure.Stage != StageStart || !errors.Is(err, refusal) {
		t.Fatalf("start failure lost: %v", err)
	}
	if lease, loaded := h.Snapshot("engine"); lease != "" || loaded {
		t.Fatalf("no occurrence should be held: lease %q, loaded %v", lease, loaded)
	}
	if acquired, released := book.counts(); acquired != 1 || released != 1 {
		t.Fatalf("unused lease: %d acquired, %d released", acquired, released)
	}
}
