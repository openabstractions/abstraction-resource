package service

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

func TestBorrowerYieldStopJoinsDirectRequestAndItsRecord(t *testing.T) {
	active := make(chan struct{})
	resume := make(chan struct{})
	log := &recordedLog{}
	writer := &heldLeaseLog{Handler: log.logger().Handler(), entered: make(chan struct{}), resume: resume, stop: t.Context().Done()}
	var activeOnce sync.Once
	path := filepath.Join(t.TempDir(), "leases.json")
	owner := Subject{Program: `C:\fixture-borrower-lender.exe`, Account: bindAccount}
	borrower := modelhost(bindAccount)
	book := cardBook(t, card(120*gib), BookOptions{Path: path, Hold: (&lendGate{}).check, Log: slog.New(writer),
		Standing: func(_ context.Context, _ Subject, _, _ string) error {
			activeOnce.Do(func() { close(active) })
			return nil
		},
	})
	holding := acquired(t, book, owner, instrument.Card0, 8*gib)
	member := acquired(t, book, borrower, instrument.Card0, 4*gib)
	if got := book.AddBorrower(t.Context(), owner, boundPeer(), holding, member, borrower.Program); got.Outcome != wire.GroupChangeOutcomeApplied {
		t.Fatal(got)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	host := newRestoredWakeHost(t, book)
	stopping := make(chan struct{})
	host.OnStopped = func() { close(stopping) }
	served := make(chan error, 1)
	go func() { served <- host.Serve(t.Context()) }()
	receiveRestoredWake(t, active)

	call, cancel := context.WithCancel(t.Context())
	defer cancel()
	if got := book.YieldBorrowers(call, owner, boundPeer(), holding, "fixture"); got.Outcome != wire.GroupChangeOutcomeApplied || got.Borrowers != 1 {
		t.Fatal(got)
	}
	cancel()
	requests := book.page(borrower, 0).Requests
	if len(requests) != 1 || requests[0].Lease != member {
		t.Fatalf("the caller's cancellation ended a Host-owned request: %+v", requests)
	}
	writer.armed.Store(true)
	closed := make(chan error, 1)
	go func() { closed <- host.Close() }()
	if err := receiveRestoredWake(t, closed); err != nil {
		t.Fatal(err)
	}
	receiveRestoredWake(t, stopping)
	receiveRestoredWake(t, writer.entered)
	if got := book.Answer(borrower, requests[0].ID, wire.YieldAnswerYielded, "fixture"); got.Recorded {
		t.Fatal("late answer was recorded after the Host stopped")
	}
	if got := book.YieldBorrowers(t.Context(), owner, boundPeer(), holding, "late fixture"); got.Outcome != wire.GroupChangeOutcomeUnavailable || got.Borrowers != 0 {
		t.Fatalf("late batch admission: %+v", got)
	}
	second := newRestoredWakeHost(t, book)
	rejected := make(chan error, 1)
	go func() { rejected <- second.Serve(t.Context()) }()
	if err := receiveRestoredWake(t, rejected); err == nil {
		t.Fatal("a second Host took ownership during the record")
	}
	select {
	case err := <-served:
		t.Fatalf("Serve returned before the borrower's record was tried: %v", err)
	default:
	}
	close(resume)
	if err := receiveRestoredWake(t, served); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != string(before) {
		t.Fatalf("the unanswered request edited the lease file: %q, %v", data, err)
	}
	var asks, batches int
	for _, line := range log.records(t) {
		switch line["oa_event"] {
		case "resource.ask":
			asks++
			if line["lease.private"] != member || line["answer.private"] != AnswerUnanswered {
				t.Fatalf("stopped ask record: %+v", line)
			}
		case "resource.yield_borrowers":
			batches++
		}
	}
	if asks != 1 || batches != 1 {
		t.Fatalf("got %d ask and %d batch records", asks, batches)
	}
}

func TestBorrowerYieldStopUsesOnlyAnAdmittedConfirmationRead(t *testing.T) {
	for _, kind := range []string{"freed", "unchanged", "unavailable"} {
		t.Run(kind, func(t *testing.T) {
			active := make(chan struct{})
			in := card(120 * gib)
			started, resume := make(chan struct{}), make(chan struct{})
			var activeOnce sync.Once
			var armed atomic.Bool
			var attempts atomic.Int32
			fixture := fixtureBorrowerInstrument{fake: in, check: func() error {
				if !armed.Load() {
					return nil
				}
				if attempts.Add(1) == 1 {
					close(started)
				}
				select {
				case <-resume:
				case <-t.Context().Done():
					return t.Context().Err()
				}
				if kind == "unavailable" {
					return errors.New("fixture measurement unavailable")
				}
				return nil
			}}
			log := &recordedLog{}
			book, err := OpenBook(BookOptions{Table: NewTable(fixture, nil, time.Nanosecond), Hold: (&lendGate{}).check, Log: log.logger(),
				Standing: func(context.Context, Subject, string, string) error {
					activeOnce.Do(func() { close(active) })
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			owner := Subject{Program: `C:\fixture-borrower-holding.exe`, Account: bindAccount}
			holding := acquired(t, book, owner, instrument.Card0, 8*gib)
			borrower := newHolder(t, book, in, "yield-stop-member", 4*gib, manual)
			if got := book.AddBorrower(t.Context(), owner, boundPeer(), holding, borrower.lease, borrower.who.Program); got.Outcome != wire.GroupChangeOutcomeApplied {
				t.Fatal(got)
			}
			host := newRestoredWakeHost(t, book)
			served := make(chan error, 1)
			go func() { served <- host.Serve(t.Context()) }()
			receiveRestoredWake(t, active)
			if got := book.YieldBorrowers(t.Context(), owner, boundPeer(), holding, "fixture"); got.Outcome != wire.GroupChangeOutcomeApplied || got.Borrowers != 1 {
				t.Fatal(got)
			}
			request := borrower.request(t)
			armed.Store(true)
			if kind == "freed" {
				borrower.free()
			}
			if got := book.Answer(borrower.who, request.ID, wire.YieldAnswerYielded, "fixture"); !got.Recorded {
				t.Fatal("the current borrower answer was not recorded")
			}
			receiveRestoredWake(t, started)
			closed := make(chan error, 1)
			go func() { closed <- host.Close() }()
			if err := receiveRestoredWake(t, closed); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-served:
				t.Fatalf("Serve returned while the confirmation read was held: %v", err)
			default:
			}
			close(resume)
			if err := receiveRestoredWake(t, served); err != nil {
				t.Fatal(err)
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("a new confirmation read began after stop: %d reads", got)
			}
			if has := book.hasBorrowers(holding); has != (kind != "freed") {
				t.Fatalf("lease did not reflect the confirmation (%s): borrower present %v", kind, has)
			}
			want := AnswerUnanswered
			if kind == "freed" {
				want = AnswerYielded
			}
			var recorded bool
			for _, line := range log.records(t) {
				if line["oa_event"] == "resource.ask" && line["lease.private"] == borrower.lease {
					if recorded || line["answer.private"] != want {
						t.Fatalf("confirmation record: %+v", line)
					}
					recorded = true
				}
			}
			if !recorded {
				t.Fatal("no ask record for the confirmed request")
			}
		})
	}
}

func TestBorrowerYieldPanicReleasesUntransferredReservations(t *testing.T) {
	active := make(chan struct{})
	var activeOnce sync.Once
	var armed atomic.Bool
	var reads atomic.Int32
	failure := errors.New("fixture second request preparation failed")
	fixture := fixtureBorrowerInstrument{fake: card(120 * gib), check: func() error {
		if armed.Load() && reads.Add(1) == 2 {
			panic(failure)
		}
		return nil
	}}
	book, err := OpenBook(BookOptions{Table: NewTable(fixture, nil, time.Nanosecond), Hold: (&lendGate{}).check,
		Standing: func(context.Context, Subject, string, string) error {
			activeOnce.Do(func() { close(active) })
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := Subject{Program: `C:\fixture-batch-owner.exe`, Account: bindAccount}
	holding := acquired(t, book, owner, instrument.Card0, 8*gib)
	first := Subject{Program: fixtureProgram(`C:\fixture-batch-first.exe`), Account: bindAccount}
	second := Subject{Program: fixtureProgram(`C:\fixture-batch-second.exe`), Account: bindAccount}
	for _, who := range []Subject{first, second} {
		member := acquired(t, book, who, instrument.Card0, 4*gib)
		if got := book.AddBorrower(t.Context(), owner, boundPeer(), holding, member, who.Program); got.Outcome != wire.GroupChangeOutcomeApplied {
			t.Fatal(got)
		}
	}
	host, stop := serveRestoredWake(t, book, nil)
	receiveRestoredWake(t, active)
	armed.Store(true)
	func() {
		defer func() {
			if got := recover(); got != failure {
				t.Fatalf("unexpected preparation result: %v", got)
			}
		}()
		book.YieldBorrowers(t.Context(), owner, boundPeer(), holding, "fixture")
	}()
	if len(book.page(first, 0).Requests) != 1 || len(book.page(second, 0).Requests) != 0 {
		t.Fatal("the preparation did not stop between the two requests")
	}
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
	stop()
	book.mu.Lock()
	n, idle := book.borrowerBatches, book.borrowersIdle
	book.mu.Unlock()
	if n != 0 || idle != nil {
		t.Fatalf("borrower reservations were left after Serve: %d", n)
	}
}

type fixtureBorrowerInstrument struct {
	*fake
	check func() error
}

func (i fixtureBorrowerInstrument) Read(resource string) (instrument.Reading, error) {
	if err := i.check(); err != nil {
		return instrument.Reading{}, err
	}
	return i.fake.Read(resource)
}
