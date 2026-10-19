package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

func TestLeaseObservePlacesShareBoxesAndLeaveOtherAppsRoom(t *testing.T) {
	var reports int
	places := newLeaseCallPlaces(func(error) { reports++ })
	take := func(program string) (*leaseCall, bool) {
		c := &leaseCall{places: places}
		ok := c.take(observeCall, Subject{Account: "fixture-account", Program: program})
		t.Cleanup(c.done)
		return c, ok
	}
	var first *leaseCall
	for i := 1; i <= 24; i++ {
		c, ok := take(fmt.Sprintf("box:fixture/%016x", i))
		if !ok {
			t.Fatalf("app observation %d was refused early", i)
		}
		if first == nil {
			first = c
		}
	}
	excess, ok := take("box:fixture/aaaaaaaaaaaaaaaa")
	if ok || reports != 0 {
		t.Fatalf("app wait admitted=%v, reports before immediate read=%d", ok, reports)
	}
	excess.reportObserveBusy()
	excess.reportObserveBusy()
	if reports != 1 {
		t.Fatalf("one run of unavailable waits reported %d times", reports)
	}
	for i := 0; i < 9; i++ {
		if _, ok := take("box:other/bbbbbbbbbbbbbbbb"); !ok {
			t.Fatalf("the per-app owner added a second global gate at app call %d", i+1)
		}
	}
	first.done()
	if _, ok := take("box:fixture/aaaaaaaaaaaaaaaa"); !ok {
		t.Fatal("a completed handler did not return its app's wait place")
	}
}

func TestLeaseObserveQuotaReadsReadyWithoutTakingAWait(t *testing.T) {
	book := cardBook(t, card(120*gib), BookOptions{Hold: (&lendGate{}).check})
	c := servedWithLeases(t, book.table, book)
	acquire := func() string {
		t.Helper()
		got, err := c.Acquire(instrument.Card0, gib, 0)
		if err != nil || got.Outcome != wire.AcquireOutcomeAcquired {
			t.Fatalf("fixture acquire: %+v, %v", got, err)
		}
		return got.Lease.ID
	}
	holding, borrower := acquire(), acquire()
	if got, err := c.AddBorrower(t.Context(), holding, borrower, self(t)); err != nil || got.Outcome != wire.GroupChangeOutcomeApplied {
		t.Fatalf("fixture borrower: %+v, %v", got, err)
	}

	waitCtx, cancelWaits := context.WithCancel(t.Context())
	defer cancelWaits()
	waited := make(chan struct{}, 24)
	// All existing calls watch beyond the fixture's next request, so that
	// posting that request can't give back a place before the limit read.
	for range cap(waited) {
		go func() {
			_, _ = c.Observe(waitCtx, book.cursor(1<<32), 20*time.Second)
			waited <- struct{}{}
		}()
	}
	for book.observe.Waiting() != cap(waited) {
		if t.Context().Err() != nil {
			t.Fatalf("expected 24 real Watch waiters, got %d", book.observe.Waiting())
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	page, err := c.Observe(ctx, "", 10*time.Second)
	var unavailable *wire.ServiceError
	if !errors.As(err, &unavailable) || unavailable.Code != wire.ServiceErrorCodePolicyUnavailable || len(page.Requests) != 0 || page.Next != "" {
		t.Fatalf("empty app-limit observation: %+v, %v", page, err)
	}
	for _, invalid := range []struct {
		cursor string
		wait   time.Duration
	}{{"fixture:invalid-cursor", time.Second}, {"", MaxObserveWait + time.Millisecond}} {
		_, err := c.Observe(ctx, invalid.cursor, invalid.wait)
		var detail *wire.ServiceError
		if !errors.As(err, &detail) || detail.Code != wire.ServiceErrorCodeInvalidRequest {
			t.Fatalf("invalid observation under app quota: %v", err)
		}
	}
	if page, err := c.Observe(ctx, "", 0); err != nil || len(page.Requests) != 0 || page.Next == "" {
		t.Fatalf("ordinary immediate observation: %+v, %v", page, err)
	}
	if got, err := c.YieldBorrowers(ctx, holding, "fixture"); err != nil || got.Outcome != wire.GroupChangeOutcomeApplied || got.Borrowers != 1 {
		t.Fatalf("fixture yield: %+v, %v", got, err)
	}
	page, err = c.Observe(ctx, "", 10*time.Second)
	if err != nil || len(page.Requests) != 1 || page.Requests[0].Lease != borrower || page.Next == "" {
		t.Fatalf("ready request at an app's quota: %+v, %v", page, err)
	}
	if n := book.observe.Waiting(); n != cap(waited) {
		t.Fatalf("ready read changed the existing Wait slots: %d", n)
	}
	if got, err := c.Answer(ctx, page.Requests[0].ID, wire.YieldAnswerRefused, "fixture"); err != nil || !got.Recorded {
		t.Fatalf("answer at an app's quota: %+v, %v", got, err)
	}
	cancelWaits()
	for range cap(waited) {
		receiveRestoredWake(t, waited)
	}
}
