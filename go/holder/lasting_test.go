package holder

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	res "github.com/openabstractions/abstraction-resource/go/client"
)

// fakeLifetime is the renew_by distance of a lease on the clock in
// lastingLeases, the resource service's DefaultLifetime. It is a lease's
// clock, never a wait.
const fakeLifetime = 30 * time.Second

// lastingRenew is the Renew interval of the idle test: short, so a renewal
// pass on the clock would show many times within lastingIdle. lastingSettle
// lets the load's own passes finish: two intervals measured enough on the
// owner's machine, four leaves twice that margin.
const (
	lastingRenew  = 5 * time.Millisecond
	lastingSettle = 4 * lastingRenew
	lastingIdle   = 40 * lastingRenew
)

// lastingLeases is a lease service that gives a bound lease the far
// renew_by the resource service writes once for a lease that lives with its
// process (RES-L4). It counts every call.
type lastingLeases struct {
	mu       sync.Mutex
	seq      int
	bound    map[string]bool
	live     map[string]bool
	refuse   map[string]bool
	renews   int
	released []string
}

func newLastingLeases() *lastingLeases {
	return &lastingLeases{bound: map[string]bool{}, live: map[string]bool{}, refuse: map[string]bool{}}
}

func (f *lastingLeases) Acquire(resource string, amount int64, _ time.Duration) (res.AcquireResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	id := fmt.Sprintf("lease-%d", f.seq)
	f.live[id] = true
	soon := time.Now().Add(fakeLifetime).UTC().Format(time.RFC3339Nano)
	return res.AcquireResult{Outcome: res.AcquireOutcomeAcquired,
		Lease: &res.Lease{ID: id, Resource: resource, Amount: amount, RenewBy: soon}}, nil
}

func (f *lastingLeases) BindProcess(id string, _ int) (res.ProcessBindResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bound[id] = true
	return res.ProcessBindResult{Outcome: res.ProcessBindOutcomeBound}, nil
}

func (f *lastingLeases) Renew(id string) (res.LeaseChange, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renews++
	if !f.live[id] || f.refuse[id] {
		delete(f.live, id)
		return res.LeaseChange{}, nil
	}
	by := time.Now().Add(fakeLifetime)
	if f.bound[id] {
		by = time.Now().AddDate(100, 0, 0)
	}
	return res.LeaseChange{Applied: true, Lease: &res.Lease{ID: id, RenewBy: by.UTC().Format(time.RFC3339Nano)}}, nil
}

func (*lastingLeases) Label(string, string) (res.LeaseChange, error) {
	return res.LeaseChange{Applied: true}, nil
}

func (f *lastingLeases) Release(id string) (res.LeaseChange, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, id)
	applied := f.live[id]
	delete(f.live, id)
	return res.LeaseChange{Applied: applied}, nil
}

func (f *lastingLeases) Observe(ctx context.Context, _ string, _ time.Duration) (res.YieldPage, error) {
	<-ctx.Done()
	return res.YieldPage{}, ctx.Err()
}

func (f *lastingLeases) Answer(context.Context, string, res.YieldAnswer, string) (res.AnswerResult, error) {
	return res.AnswerResult{Recorded: true}, nil
}

func (f *lastingLeases) counts() (renews int, released []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.renews, append([]string(nil), f.released...)
}

// exitingOwned is a process component that signals its own exit
// (Exiter), as an engine process does.
type exitingOwned struct {
	mu     sync.Mutex
	alive  bool
	exited chan struct{}
}

func newExitingOwned() *exitingOwned {
	return &exitingOwned{alive: true, exited: make(chan struct{})}
}

func (o *exitingOwned) PID() int                    { return 4242 }
func (o *exitingOwned) Ready(context.Context) error { return nil }
func (o *exitingOwned) Alive() bool                 { o.mu.Lock(); defer o.mu.Unlock(); return o.alive }
func (o *exitingOwned) Exited() <-chan struct{}     { return o.exited }
func (o *exitingOwned) Stop() bool                  { o.exit(); return true }
func (o *exitingOwned) exit() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.alive {
		o.alive = false
		close(o.exited)
	}
}

func exitingBy(o *exitingOwned) func() (Component, error) {
	return func() (Component, error) {
		return Component{Amount: 4096, Start: func(context.Context) (Owned, error) { return o, nil }}, nil
	}
}

// A resident whose lease lives with its bound process is renewed once after
// the bind, to read that renew_by, and then only on the request path: no
// renewal pass touches it while it idles. A request that finds its lease
// ended (a revoked rule) unloads it and loads it under a new lease.
func TestLastingLeaseIsConfirmedOnlyOnTheRequestPath(t *testing.T) {
	leases := newLastingLeases()
	h, err := New(Options{Leases: leases, Resource: "card:0", Idle: time.Hour, Renew: lastingRenew})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() { h.Run(ctx); close(ran) }()
	defer func() { cancel(); <-ran; h.Close() }()
	first := newExitingOwned()
	if err := h.Ensure(context.Background(), "chat", exitingBy(first)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(lastingSettle)
	settled, _ := leases.counts()
	time.Sleep(lastingIdle)
	if renews, _ := leases.counts(); renews != settled {
		t.Fatalf("%d renewals of a lasting lease while idle", renews-settled)
	}
	if err := h.Ensure(context.Background(), "chat", exitingBy(newExitingOwned())); err != nil {
		t.Fatal(err)
	}
	if renews, _ := leases.counts(); renews != settled+1 {
		t.Fatalf("a request confirmed the lease %d times", renews-settled)
	}
	lease, _ := h.Snapshot("chat")
	leases.mu.Lock()
	leases.refuse[lease] = true
	leases.mu.Unlock()
	second := newExitingOwned()
	if err := h.Ensure(context.Background(), "chat", exitingBy(second)); err != nil {
		t.Fatal(err)
	}
	if now, _ := h.Snapshot("chat"); now == lease || first.Alive() || !second.Alive() {
		t.Fatalf("lease %s after %s; first alive %v, second alive %v", now, lease, first.Alive(), second.Alive())
	}
}

// A component that signals its exit gives its lasting lease back on the
// exit itself, with no renewal or sweep on a clock: Renew is an hour.
func TestExitGivesTheLastingLeaseBackWithoutAClock(t *testing.T) {
	leases := newLastingLeases()
	h, err := New(Options{Leases: leases, Resource: "card:0", Idle: time.Hour, Renew: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() { h.Run(ctx); close(ran) }()
	defer func() { cancel(); <-ran; h.Close() }()
	o := newExitingOwned()
	if err := h.Ensure(context.Background(), "chat", exitingBy(o)); err != nil {
		t.Fatal(err)
	}
	lease, _ := h.Snapshot("chat")
	o.exit()
	for deadline := time.Now().Add(eventWait(t)); ; time.Sleep(lastingRenew) {
		if _, released := leases.counts(); len(released) == 1 && released[0] == lease && len(h.Residents()) == 0 {
			return
		}
		if time.Now().After(deadline) {
			_, released := leases.counts()
			t.Fatalf("the exit did not give the lease back: released %v, residents %v", released, h.Residents())
		}
	}
}
