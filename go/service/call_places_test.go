package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

func TestLeaseCallPlacesShareBoxesAndKeepRoomForAnotherApp(t *testing.T) {
	for _, spec := range []struct {
		name        string
		kind        leaseCallClass
		all, perApp int
	}{{"record", recordCall, 16, 12}, {"reading", readingCall, 4, 3}} {
		t.Run(spec.name, func(t *testing.T) {
			reports := 0
			places := newLeaseCallPlaces(func(error) { reports++ })
			take := func(program string) (*leaseCall, bool) {
				c := &leaseCall{places: places}
				ok := c.take(spec.kind, Subject{Account: "fixture-account", Program: program})
				t.Cleanup(c.done)
				return c, ok
			}
			var last *leaseCall
			for i := 0; i < spec.perApp; i++ {
				call, ok := take(fmt.Sprintf("box:fixture/%016x", 1+i))
				if !ok {
					t.Fatal("an app place was refused early")
				}
				last = call
			}
			for i := 0; i < 2; i++ {
				if _, ok := take("box:fixture/aaaaaaaaaaaaaaaa"); ok {
					t.Fatal("another box escaped its app's limit")
				}
			}
			if reports != 1 {
				t.Fatalf("one run of refusals reported %d times", reports)
			}
			for i := spec.perApp; i < spec.all; i++ {
				if _, ok := take("box:other/bbbbbbbbbbbbbbbb"); !ok {
					t.Fatal("a different app was refused before the overall limit")
				}
			}
			if _, ok := take("box:third/cccccccccccccccc"); ok || reports != 2 {
				t.Fatalf("overall limit: admitted=%v, reports=%d", ok, reports)
			}
			last.done()
			if _, ok := take("box:third/cccccccccccccccc"); !ok {
				t.Fatal("a returned place could not be reused")
			}
		})
	}
}

func TestLeaseCallPlacesKeepMaintenanceMovingWhileLogIsHeld(t *testing.T) {
	resume := make(chan struct{})
	log := &recordedLog{}
	writer := &heldLeaseLog{Handler: log.logger().Handler(), entered: make(chan struct{}), resume: resume, stop: t.Context().Done()}
	var refused atomic.Bool
	book := cardBook(t, card(120*gib), BookOptions{Hold: (&lendGate{}).check, Log: slog.New(writer),
		Standing: func(context.Context, Subject, string, string) error {
			if refused.Load() {
				return errors.New("fixture Standing refusal")
			}
			return nil
		},
	})
	c := servedWithLeases(t, book.table, book)
	acquire := func() string {
		t.Helper()
		got, err := c.Acquire(instrument.Card0, gib, 0)
		if err != nil || got.Outcome != wire.AcquireOutcomeAcquired {
			t.Fatalf("fixture acquire: %+v, %v", got, err)
		}
		return got.Lease.ID
	}
	holding, borrower, toRelease, toRefuse := acquire(), acquire(), acquire(), acquire()
	if got, err := c.AddBorrower(t.Context(), holding, borrower, self(t)); err != nil || got.Outcome != wire.GroupChangeOutcomeApplied {
		t.Fatalf("fixture borrower: %+v, %v", got, err)
	}
	if got, err := c.YieldBorrowers(t.Context(), holding, "fixture"); err != nil || got.Outcome != wire.GroupChangeOutcomeApplied || got.Borrowers != 1 {
		t.Fatalf("fixture yield: %+v, %v", got, err)
	}
	page, err := c.Observe(t.Context(), "", time.Second)
	if err != nil || len(page.Requests) != 1 {
		t.Fatalf("fixture request: %+v, %v", page, err)
	}
	request := page.Requests[0]
	book.mu.Lock()
	batch := book.borrowersIdle
	book.mu.Unlock()
	writer.armed.Store(true)
	labels := make(chan error, 12)
	for i := 0; i < cap(labels); i++ {
		go func() {
			_, err := c.LabelContext(t.Context(), holding, fmt.Sprintf("fixture label %d", i))
			labels <- err
		}()
	}
	receiveRestoredWake(t, writer.entered)
	waiting := func() int {
		book.records.mu.Lock()
		defer book.records.mu.Unlock()
		return len(book.records.pending)
	}
	for waiting() != cap(labels)-1 {
		if t.Context().Err() != nil {
			t.Fatalf("the running and queued label records never filled the app's places: %d queued", waiting())
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if got, err := c.AcquireFreeContext(ctx, instrument.Card0, gib); err != nil || got.Outcome != wire.AcquireFreeOutcomeUnavailable {
		t.Fatalf("full record places: %+v, %v", got, err)
	}
	if got, err := c.RemoveBorrower(ctx, holding, borrower); err != nil || got.Outcome != wire.GroupChangeOutcomeUnavailable || got.Borrowers != 0 {
		t.Fatalf("full group call: %+v, %v", got, err)
	}
	if got, err := c.RenewContext(ctx, holding); err != nil || !got.Applied {
		t.Fatalf("renewal behind held log: %+v, %v", got, err)
	}
	if got, err := c.ReleaseContext(ctx, toRelease); err != nil || !got.Applied {
		t.Fatalf("release behind held log: %+v, %v", got, err)
	}
	refused.Store(true)
	if got, err := c.RenewContext(ctx, toRefuse); err != nil || got.Applied {
		t.Fatalf("refused renewal behind held log: %+v, %v", got, err)
	}
	for range 2 {
		if got, err := c.Answer(ctx, request.ID, wire.YieldAnswerRefused, "fixture refusal"); err != nil || !got.Recorded {
			t.Fatalf("answer behind held log: %+v, %v", got, err)
		}
	}
	close(resume)
	for range cap(labels) {
		if err := receiveRestoredWake(t, labels); err != nil {
			t.Fatal(err)
		}
	}
	receiveRestoredWake(t, batch)
	var refusal, ask int
	for i, line := range log.records(t) {
		if line["lease.private"] != borrower {
			continue
		}
		switch line["oa_event"] {
		case "resource.refusal":
			if refusal != 0 {
				t.Fatal("the same answer was logged twice")
			}
			refusal = i + 1
		case "resource.ask":
			ask = i + 1
		}
	}
	if refusal == 0 || ask <= refusal {
		t.Fatalf("the refusal did not precede its ask record: %d, %d", refusal, ask)
	}
}

func TestLeaseCallPlacesRefuseAReadingCallBeforeWork(t *testing.T) {
	in := card(120 * gib)
	entered := make(chan struct{}, 3)
	resume := make(chan struct{})
	table := NewTable(in, nil, time.Nanosecond)
	c := served(t, table, func(ctx context.Context, _ *identity.Peer, _, _ string) error {
		select {
		case entered <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	results := make(chan error, cap(entered))
	for range cap(entered) {
		go func() {
			_, err := c.HoldersContext(t.Context(), instrument.Card0, true)
			results <- err
		}()
	}
	for range cap(entered) {
		receiveRestoredWake(t, entered)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	_, err := c.ResourcesContext(ctx)
	var unavailable *wire.ServiceError
	if !errors.As(err, &unavailable) || unavailable.Code != wire.ServiceErrorCodePolicyUnavailable {
		t.Fatalf("full reading places returned %v", err)
	}
	in.mu.Lock()
	measured := in.reads
	in.mu.Unlock()
	if measured != 0 {
		t.Fatalf("a refused reading place started a measurement: %d reads", measured)
	}
	close(resume)
	for range cap(entered) {
		if err := receiveRestoredWake(t, results); err != nil {
			t.Fatal(err)
		}
	}
}
