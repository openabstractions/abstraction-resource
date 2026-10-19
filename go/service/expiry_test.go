package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

// settableClock is a book clock the test moves by hand.
type settableClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *settableClock) read() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *settableClock) set(at time.Time) {
	c.mu.Lock()
	c.now = at
	c.mu.Unlock()
}

// steppingClock moves one millisecond forward on every read.
type steppingClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *steppingClock) read() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(time.Millisecond)
	return c.now
}

// followed starts followExpiry for book and returns a channel that receives
// once per expiry pass and a channel of the errors it reported.
func followed(t *testing.T, book *Book) (<-chan struct{}, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	passes := make(chan struct{}, 16)
	reports := make(chan error, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		book.followExpiry(ctx, func(err error) { reports <- err }, func() { passes <- struct{}{} })
	}()
	t.Cleanup(func() { cancel(); <-done })
	return passes, reports
}

func awaitPass(t *testing.T, passes <-chan struct{}) {
	t.Helper()
	select {
	case <-passes:
	case <-t.Context().Done():
		t.Fatal("no expiry pass before the test's deadline")
	}
}

// RES-L4, RES-L7: when the earliest renew_by passes, the host's follower ends
// that lease and decides every remaining lease again. A decision it cannot
// obtain is reported, and its lease stands.
func TestExpiryFollowerEndsTheDueLeaseAndReportsAnUnavailableRecheck(t *testing.T) {
	start := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	clock := &settableClock{now: start}
	outage := false
	var mu sync.Mutex
	book := cardBook(t, card(120*gib), BookOptions{Now: clock.read, Lifetime: time.Minute,
		Standing: func(context.Context, Subject, string, string) error {
			mu.Lock()
			defer mu.Unlock()
			if outage {
				return ErrPolicyUnavailable
			}
			return nil
		}})
	due := Subject{Program: `C:\oa\modelhostd.exe`, Account: "S-1-5-21-7-1001"}
	kept := Subject{Program: `C:\oa\thenoise.exe`, Account: "S-1-5-21-7-1001"}
	if got := book.Acquire(t.Context(), due, &identity.Peer{}, instrument.Card0, gib, 0); got.Lease == nil {
		t.Fatal(got.Outcome)
	}
	clock.set(start.Add(30 * time.Second))
	if got := book.Acquire(t.Context(), kept, &identity.Peer{}, instrument.Card0, gib, 0); got.Lease == nil {
		t.Fatal(got.Outcome)
	}
	clock.set(start.Add(time.Minute))
	mu.Lock()
	outage = true
	mu.Unlock()

	passes, reports := followed(t, book)
	awaitPass(t, passes)
	if left := leasesOf(book, due, instrument.Card0); len(left) != 0 {
		t.Fatalf("the lease past its renew_by stands: %v", left)
	}
	if left := leasesOf(book, kept, instrument.Card0); len(left) != 1 {
		t.Fatalf("an unavailable recheck ended a lease: %v", left)
	}
	select {
	case err := <-reports:
		if !errors.Is(err, ErrPolicyUnavailable) {
			t.Fatalf("reported %v", err)
		}
	default:
		t.Fatal("the unavailable recheck was not reported")
	}
}

// RES-L4: a lease granted after the follower started, with nothing to follow,
// ends at its renew_by.
func TestExpiryFollowerArmsForALeaseGrantedLater(t *testing.T) {
	clock := &steppingClock{now: time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)}
	book := cardBook(t, card(120*gib), BookOptions{Now: clock.read, Lifetime: time.Nanosecond})
	passes, reports := followed(t, book)
	who := asker()
	if got := book.Acquire(t.Context(), who, &identity.Peer{}, instrument.Card0, gib, 0); got.Lease == nil {
		t.Fatal(got.Outcome)
	}
	awaitPass(t, passes)
	if left := leasesOf(book, who, instrument.Card0); len(left) != 0 {
		t.Fatalf("the lease past its renew_by stands: %v", left)
	}
	select {
	case err := <-reports:
		t.Fatalf("a permitted recheck reported %v", err)
	default:
	}
}
