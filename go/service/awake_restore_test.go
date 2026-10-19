package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

var restoredWakeOwner = Subject{Program: `C:\restored-card.exe`, Account: "restored-account"}

func savedWakeBook(t *testing.T, acquire func(*Book)) BookOptions {
	t.Helper()
	options := BookOptions{
		Path:     filepath.Join(t.TempDir(), "leases.json"),
		Table:    NewTable(card(120*gib), nil, time.Nanosecond),
		Hold:     permitGate,
		Standing: permitStanding,
		Lifetime: time.Hour,
	}
	book, err := OpenBook(options)
	if err != nil {
		t.Fatal(err)
	}
	acquire(book)
	options.Table = NewTable(card(120*gib), nil, time.Nanosecond)
	return options
}

func acquireSavedWake(t *testing.T, book *Book, who Subject) string {
	t.Helper()
	result := book.Acquire(t.Context(), who, &identity.Peer{}, ResourceAwake, 0, 0)
	if result.Outcome != wire.AcquireOutcomeAcquired || result.Lease == nil {
		t.Fatalf("acquire wake: %+v", result)
	}
	return result.Lease.ID
}

func receiveRestoredWake[T any](t *testing.T, from <-chan T) T {
	t.Helper()
	// Give the fixture's Host and policy workers time to settle on a busy machine.
	const restoredWakeWait = 5 * time.Second
	select {
	case value := <-from:
		return value
	case <-time.After(restoredWakeWait):
		t.Fatal("timed out waiting for lease check")
	}
	var zero T
	return zero
}

var restoredWakeEndpoints atomic.Uint64

func awaitFixtureWake(t *testing.T, book *Book) {
	t.Helper()
	book.mu.Lock()
	revision := book.wake.revision
	for book.wake.system.settled < revision || book.wake.display.settled < revision {
		changed := book.nextWakeChange()
		book.mu.Unlock()
		receiveRestoredWake(t, changed)
		book.mu.Lock()
	}
	book.mu.Unlock()
}

func newRestoredWakeHost(t *testing.T, book *Book) *Host {
	t.Helper()
	endpoint := listen.Endpoint(fmt.Sprintf("resource-restore-test-%d-%d", os.Getpid(), restoredWakeEndpoints.Add(1)))
	if err := listen.CanEver(endpoint, Bound); err != nil {
		t.Skip("fixture cannot bind callers here: ", err)
	}
	host, err := Listen(endpoint, book.table)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close() })
	if err := host.EnableLeases(book); err != nil {
		t.Fatal(err)
	}
	return host
}

func serveRestoredWake(t *testing.T, book *Book, report func(error)) (*Host, func()) {
	t.Helper()
	host := newRestoredWakeHost(t, book)
	host.OnError = report
	done := make(chan error, 1)
	go func() { done <- host.Serve(t.Context()) }()
	stopped := false
	stop := func() {
		t.Helper()
		if stopped {
			return
		}
		stopped = true
		if err := host.Close(); err != nil {
			t.Fatal(err)
		}
		if err := receiveRestoredWake(t, done); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(stop)
	return host, stop
}

func TestRestoredLeaseLimitsSavedDeadlineAndKeepsMonotonicTime(t *testing.T) {
	for _, drift := range []time.Duration{
		-2 * time.Hour, -31 * time.Second, -29 * time.Second, -time.Second, 0,
		time.Second, 29 * time.Second, 31 * time.Second, 2 * time.Hour,
	} {
		t.Run(drift.String(), func(t *testing.T) {
			now := time.Now()
			saved := now.Add(drift).Round(0)
			group := &record{ID: "lease-1", Resource: instrument.Card0, Amount: 3 * gib,
				Program: restoredWakeOwner.Program, Account: restoredWakeOwner.Account,
				Since: now.Add(-time.Hour), RenewBy: saved, Borrowers: []string{"lease-2"}}
			member := &record{ID: "lease-2", Resource: instrument.Card0, Amount: 2 * gib,
				Program: restoredWakeOwner.Program, Account: restoredWakeOwner.Account,
				Since: now.Add(-time.Hour), RenewBy: saved}
			path := savedLeaseDeadlineFixture(t, group, member)
			clock := &settableClock{now: now}
			reads := 0
			book := cardBook(t, card(100*gib), BookOptions{Path: path, Now: func() time.Time {
				reads++
				return clock.read()
			}})
			if reads != 1 {
				t.Fatalf("OpenBook sampled the clock %d times", reads)
			}
			if drift <= 0 {
				if len(book.Leases()) != 0 || book.shortenedRestoredDeadlines {
					t.Fatal("an elapsed saved deadline was restored")
				}
				return
			}
			restored := book.leases[group.ID]
			want := now.Add(min(drift, DefaultLifetime))
			if restored == nil || !restored.restored || restored.RenewBy != want ||
				restored.RenewBy == restored.RenewBy.Round(0) || restored.RenewBy.After(saved) {
				t.Fatalf("restored deadline differs from %v: %+v", want, restored)
			}
			if book.shortenedRestoredDeadlines != (drift > DefaultLifetime) ||
				len(restored.Borrowers) != 1 || restored.Borrowers[0] != member.ID || restored.Amount != group.Amount {
				t.Fatal("restoration changed the saved group or reservation", restored)
			}
			if free, err := book.Free(instrument.Card0, false); err != nil || free != 95*gib {
				t.Fatal("restored leases did not reserve the saved capacity", free, err)
			}
			if busy, err := book.WithNoLease(instrument.Card0, func() error { return errors.New("reserved") }); !busy || err != nil {
				t.Fatal("restored lease did not block removal", busy, err)
			}
			clock.set(want.Add(-time.Nanosecond))
			if live := book.Leases(); len(live) != 2 {
				t.Fatal("leases ended before the bounded deadline", live)
			}
			clock.set(want)
			book.Expire()
			if live := book.Leases(); len(live) != 0 {
				t.Fatal("leases outlived their bounded deadline", live)
			}
		})
	}
}

func savedLeaseDeadlineFixture(t *testing.T, leases ...*record) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "leases.json")
	data, err := json.Marshal(persisted{Profile: leaseProfile, Leases: leases})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRestoredLeaseHostQueuesShortenedSnapshotWithoutWaitingForSave(t *testing.T) {
	for _, tt := range []struct {
		name     string
		decision error
	}{
		{"permit", nil},
		{"refuse", errors.New("lease refused")},
		{"unavailable", ErrPolicyUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			clock := &settableClock{now: now}
			lease := &record{ID: "lease-1", Resource: ResourceAwake, Program: restoredWakeOwner.Program,
				Account: restoredWakeOwner.Account, Since: now.Add(-time.Hour), RenewBy: now.Add(2 * time.Hour)}
			member := *lease
			member.ID = "lease-2"
			path := savedLeaseDeadlineFixture(t, lease, &member)
			system := &platformWake{}
			synctest.Test(t, func(t *testing.T) {
				checking, decide := make(chan struct{}), make(chan struct{})
				writes, resume := make(chan []byte, 1), make(chan struct{})
				var checked, attempts atomic.Int32
				book := cardBook(t, card(100*gib), BookOptions{Path: path, Now: clock.read, KeepSystemAwake: system.keep,
					Standing: func(ctx context.Context, _ Subject, _, _ string) error {
						if checked.Add(1) == 1 {
							close(checking)
						}
						select {
						case <-decide:
							return tt.decision
						case <-ctx.Done():
							return ErrPolicyUnavailable
						}
					},
				})
				book.saves.write = func(target string, data []byte) {
					if attempts.Add(1) == 1 {
						writes <- data
						select {
						case <-resume:
						case <-t.Context().Done():
							return
						}
					}
					writeLeaseFile(target, data)
				}
				ctx, cancel := context.WithCancel(t.Context())
				host := &Host{listener: &admissionFixtureListener{closed: make(chan struct{})},
					book: book, table: book.table, ctx: ctx, cancel: cancel, wakeClosing: make(chan struct{})}
				done := make(chan error, 1)
				go func() { done <- host.Serve(t.Context()) }()
				t.Cleanup(func() { _ = host.Close() })
				unblocked := false
				defer func() {
					if !unblocked {
						close(resume)
					}
				}()
				data := receiveRestoredWake(t, writes)
				receiveRestoredWake(t, checking)
				var snapshot persisted
				if err := json.Unmarshal(data, &snapshot); err != nil || len(snapshot.Leases) != 2 {
					t.Fatal("startup did not save a complete snapshot", err, snapshot)
				}
				for _, saved := range snapshot.Leases {
					if !saved.RenewBy.Equal(now.Add(DefaultLifetime)) {
						t.Fatal("snapshot kept the old deadline", saved.RenewBy)
					}
				}
				if taken, _ := system.counts(); taken != 0 {
					t.Fatal("restored leases activated wake before a fresh permit")
				}
				close(decide)
				synctest.Wait()
				book.mu.Lock()
				current := book.leases[lease.ID]
				keptDeadline := current != nil && current.RenewBy.Equal(now.Add(DefaultLifetime))
				book.mu.Unlock()
				if got := book.Leases(); tt.decision != nil && !errors.Is(tt.decision, ErrPolicyUnavailable) {
					if len(got) != 0 {
						t.Fatal("refusal kept restored leases", got)
					}
				} else if len(got) != 2 || !keptDeadline {
					t.Fatal("standing did not preserve the bounded deadline", got)
				}
				wantWake := 0
				if tt.decision == nil {
					wantWake = 1
				}
				if taken, _ := system.counts(); taken != wantWake || attempts.Load() != 1 {
					t.Fatal("unexpected wake or snapshot activity while the first save was held", taken, attempts.Load())
				}
				close(resume)
				unblocked = true
				if tt.decision == nil {
					clock.set(now.Add(time.Second))
					change := book.Renew(restoredWakeOwner, lease.ID)
					book.mu.Lock()
					current := book.leases[lease.ID]
					renewed := current != nil && current.RenewBy.Equal(now.Add(DefaultLifetime+time.Second))
					book.mu.Unlock()
					if !change.Applied || !renewed {
						t.Fatal("a permitted Renew did not start a full lifetime", change)
					}
				}
				if err := host.Close(); err != nil {
					t.Fatal(err)
				}
				if err := receiveRestoredWake(t, done); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestRestoredLeaseBoundsFailedExpiryAndRepeatedRestart(t *testing.T) {
	for _, tt := range []struct {
		name        string
		crash       bool
		failedSaves bool
	}{
		{"interrupted_expiry_then_saved_cap", true, false},
		{"failed_expiry_then_saved_cap", false, false},
		{"failed_expiry_and_failed_caps", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			lease := &record{ID: "lease-1", Resource: instrument.Card0, Amount: gib,
				Program: restoredWakeOwner.Program, Account: restoredWakeOwner.Account,
				Since: now, RenewBy: now.Add(DefaultLifetime)}
			path := savedLeaseDeadlineFixture(t, lease)
			clock := &settableClock{now: now}
			options := BookOptions{Path: path, Now: clock.read}
			book := cardBook(t, card(100*gib), options)
			expiryStarted := make(chan struct{})
			finish := make(chan struct{})
			var released bool
			defer func() {
				if !released {
					close(finish)
				}
			}()
			book.saves.write = func(string, []byte) {
				close(expiryStarted)
				<-finish
			}
			host := removalFixtureHost(t, book)
			clock.set(now.Add(DefaultLifetime))
			book.Expire()
			receiveRestoredWake(t, expiryStarted)
			if len(book.Leases()) != 0 {
				t.Fatal("the live Book kept the lease after expiry")
			}
			if tt.crash {
				// Copy the complete committed predecessor while the
				// write is paused to model the crash boundary.
				predecessor, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				options.Path = filepath.Join(t.TempDir(), "interrupted.json")
				if err := os.WriteFile(options.Path, predecessor, 0600); err != nil {
					t.Fatal(err)
				}
			}
			close(finish)
			released = true
			if err := host.Close(); err != nil {
				t.Fatal(err)
			}
			book.finishWakeHost(host)
			start := now.Add(-2 * time.Hour)
			for i := range 3 {
				openAt := start.Add(time.Duration(i) * time.Second)
				clock.set(openAt)
				reopened := cardBook(t, card(100*gib), options)
				want := start.Add(DefaultLifetime)
				if tt.failedSaves {
					want = openAt.Add(DefaultLifetime)
				}
				if got := reopened.leases[lease.ID]; got == nil || !got.restored || got.RenewBy != want {
					t.Fatalf("restart %d did not use deadline %v: %+v", i, want, got)
				}
				if tt.failedSaves {
					reopened.saves.write = func(string, []byte) {}
				}
				successor := removalFixtureHost(t, reopened)
				reopened.saveShortenedRestoredDeadlines()
				if err := successor.Close(); err != nil {
					t.Fatal(err)
				}
				reopened.finishWakeHost(successor)
			}
		})
	}
}

func TestRestoredWakeNeedsStandingOnEachHost(t *testing.T) {
	systemOnly := Subject{Program: `C:\restored-system.exe`, Account: "restored-account"}
	options := savedWakeBook(t, func(book *Book) {
		gpuLeases(t, book, restoredWakeOwner)
		controller := Subject{Program: `C:\fixture-controller.exe`, Account: systemOnly.Account}
		result := book.acquireFor(t.Context(), systemOnly, controller, identity.Process{}, ResourceAwake, 0, 0)
		if result.Outcome != wire.AcquireOutcomeAcquired {
			t.Fatalf("acquire delegated system lease: %+v", result)
		}
	})
	before, err := os.ReadFile(options.Path)
	if err != nil {
		t.Fatal(err)
	}
	var system, display platformWake
	effects := make(chan string, 8)
	wake := func(kind string, counter *platformWake) func(string) (func(), error) {
		return func(why string) (func(), error) {
			release, err := counter.keep(why)
			effects <- kind
			return release, err
		}
	}
	options.KeepAwake = wake("display", &display)
	options.KeepSystemAwake = wake("system", &system)
	entered := make(chan struct{}, 8)
	allow := make(chan struct{})
	options.Standing = func(ctx context.Context, _ Subject, _, _ string) error {
		entered <- struct{}{}
		select {
		case <-allow:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	book, err := OpenBook(options)
	if err != nil {
		t.Fatal(err)
	}
	checkRequests := func(wantSystem, wantDisplay int) {
		t.Helper()
		taken, released := system.counts()
		if taken-released != wantSystem {
			t.Fatalf("system holds = %d, want %d", taken-released, wantSystem)
		}
		taken, released = display.counts()
		if taken-released != wantDisplay {
			t.Fatalf("display holds = %d, want %d", taken-released, wantDisplay)
		}
	}
	checkRequests(0, 0)
	if busy, err := book.WithNoLease(instrument.Card0, func() error { return errors.New("lost saved reservation") }); !busy || err != nil {
		t.Fatalf("restored capacity: %t, %v", busy, err)
	}
	for i := 0; i < 2; i++ {
		_, stop := serveRestoredWake(t, book, nil)
		receiveRestoredWake(t, entered)
		checkRequests(0, 0)
		close(allow)
		for {
			receiveRestoredWake(t, effects)
			book.mu.Lock()
			systemTook, systemReleased := system.counts()
			displayTook, displayReleased := display.counts()
			book.mu.Unlock()
			if systemTook-systemReleased == 1 && displayTook-displayReleased == 1 {
				break
			}
		}
		// Finish the projection that emitted the platform event before reading it.
		if rows := book.Leases(); len(rows) != 3 {
			t.Fatalf("restored leases: %+v", rows)
		}
		checkRequests(1, 1)
		stop()
		checkRequests(0, 0)
		if id, _, err := book.HoldAwakeChecked(systemOnly, "late connection"); id != "" || !errors.Is(err, errWakeHostStopped) {
			t.Fatalf("late hold: %q, %v", id, err)
		}
		if after, err := os.ReadFile(options.Path); err != nil || !bytes.Equal(before, after) {
			t.Fatalf("host changed saved leases: %v", err)
		}
		entered, allow, effects = make(chan struct{}, 8), make(chan struct{}), make(chan string, 8)
	}
}

func TestRestoredWakeUnavailablePreservesDeadlineAndRenewCanActivate(t *testing.T) {
	var id string
	options := savedWakeBook(t, func(book *Book) { id = acquireSavedWake(t, book, restoredWakeOwner) })
	var result atomic.Int32
	options.Standing = func(context.Context, Subject, string, string) error {
		switch result.Load() {
		case 1:
			return nil
		case 2:
			return errors.New("fixture refused standing")
		default:
			return ErrPolicyUnavailable
		}
	}
	system := &platformWake{}
	options.KeepSystemAwake = system.keep
	book, err := OpenBook(options)
	if err != nil {
		t.Fatal(err)
	}
	rows := book.Leases()
	if len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("restored wake: %+v", rows)
	}
	saved := rows[0].RenewBy
	reports := make(chan error, 1)
	_, stop := serveRestoredWake(t, book, func(err error) { reports <- err })
	if err := receiveRestoredWake(t, reports); !errors.Is(err, ErrPolicyUnavailable) {
		t.Fatalf("startup check: %v", err)
	}
	if renew := book.Renew(restoredWakeOwner, id); !renew.Applied || renew.Lease == nil || renew.Lease.RenewBy != saved {
		t.Fatalf("unavailable renewal: %+v", renew)
	}
	if taken, _ := system.counts(); taken != 0 {
		t.Fatalf("unavailable standing took %d requests", taken)
	}
	result.Store(1)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if renew := book.renew(cancelled, restoredWakeOwner, id); !renew.Applied || renew.Lease == nil || renew.Lease.RenewBy != saved {
		t.Fatalf("cancelled renewal: %+v", renew)
	}
	if taken, _ := system.counts(); taken != 0 {
		t.Fatalf("cancelled renewal took %d requests", taken)
	}
	if renew := book.Renew(restoredWakeOwner, id); !renew.Applied || renew.Lease == nil || renew.Lease.ID != id {
		t.Fatalf("permitted renewal: %+v", renew)
	}
	awaitFixtureWake(t, book)
	if taken, released := system.counts(); taken != 1 || released != 0 {
		t.Fatalf("permitted renewal: took %d, released %d", taken, released)
	}
	result.Store(2)
	if err := book.RecheckChecked(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rows := book.Leases(); len(rows) != 0 {
		t.Fatalf("refused lease kept: %+v", rows)
	}
	if taken, released := system.counts(); taken != 1 || released != 1 {
		t.Fatalf("refused after renewal: took %d, released %d", taken, released)
	}
	stop()
}

func TestRestoredWakeWithoutStanding(t *testing.T) {
	var id string
	options := savedWakeBook(t, func(book *Book) { id = gpuLeases(t, book, restoredWakeOwner) })
	var system, display platformWake
	options.KeepSystemAwake, options.KeepAwake = system.keep, display.keep
	options.Standing = nil
	book, err := OpenBook(options)
	if err != nil {
		t.Fatal(err)
	}
	book.mu.Lock()
	saved := book.leases[id].lease()
	book.mu.Unlock()
	if err := book.RecheckChecked(t.Context()); !errors.Is(err, ErrPolicyUnavailable) {
		t.Fatalf("missing Standing: %v", err)
	}
	if change := book.Renew(restoredWakeOwner, id); !change.Applied || change.Lease == nil || change.Lease.RenewBy != saved.RenewBy {
		t.Fatalf("renewal without Standing: %+v", change)
	}
	if systemTook, _ := system.counts(); systemTook != 0 {
		t.Fatalf("missing Standing took %d system requests", systemTook)
	}
	if displayTook, _ := display.counts(); displayTook != 0 {
		t.Fatalf("missing Standing took %d display requests", displayTook)
	}
}

func TestRestoredWakeIgnoresEarlyAndStaleStanding(t *testing.T) {
	for _, ending := range []string{"released", "expired", "revoked"} {
		t.Run(ending, func(t *testing.T) {
			var id string
			options := savedWakeBook(t, func(book *Book) { id = acquireSavedWake(t, book, restoredWakeOwner) })
			clock := &settableClock{now: time.Now()}
			options.Now = clock.read
			lookups := make(chan chan error, 4)
			options.Standing = func(ctx context.Context, _ Subject, _, _ string) error {
				answer := make(chan error, 1)
				select {
				case lookups <- answer:
				case <-ctx.Done():
					return ctx.Err()
				}
				select {
				case err := <-answer:
					return err
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			system := &platformWake{}
			options.KeepSystemAwake = system.keep
			book, err := OpenBook(options)
			if err != nil {
				t.Fatal(err)
			}
			check := func() <-chan error {
				done := make(chan error, 1)
				go func() { done <- book.RecheckChecked(t.Context()) }()
				return done
			}
			early := check()
			beforeServe := receiveRestoredWake(t, lookups)
			_, stop := serveRestoredWake(t, book, nil)
			startup := receiveRestoredWake(t, lookups)
			beforeServe <- nil
			if err := receiveRestoredWake(t, early); err != nil {
				t.Fatal(err)
			}
			if took, _ := system.counts(); took != 0 {
				t.Fatalf("early check took %d wake requests", took)
			}
			pending := check()
			whileServing := receiveRestoredWake(t, lookups)
			switch ending {
			case "released":
				if released := book.Release(restoredWakeOwner, id); !released.Applied {
					t.Fatal("the checked lease was no longer available for release")
				}
			case "expired":
				clock.set(clock.read().Add(2 * options.Lifetime))
				book.Expire()
			case "revoked":
				refused := check()
				receiveRestoredWake(t, lookups) <- errors.New("fixture revoked standing")
				if err := receiveRestoredWake(t, refused); err != nil {
					t.Fatal(err)
				}
			}
			whileServing <- nil
			if err := receiveRestoredWake(t, pending); err != nil {
				t.Fatal(err)
			}
			startup <- nil
			stop()
			if rows := book.Leases(); len(rows) != 0 {
				t.Fatalf("ended lease came back: %+v", rows)
			}
			if took, _ := system.counts(); took != 0 {
				t.Fatalf("stale check took %d wake requests", took)
			}
		})
	}
}

func TestRestoredWakeHostStopWaitsForItsWorkers(t *testing.T) {
	options := savedWakeBook(t, func(book *Book) { acquireSavedWake(t, book, restoredWakeOwner) })
	entered, cancelled, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
	options.Standing = func(ctx context.Context, _ Subject, _, _ string) error {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		select {
		case <-finish:
		case <-t.Context().Done():
		}
		return nil
	}
	var system platformWake
	options.KeepSystemAwake = system.keep
	book, err := OpenBook(options)
	if err != nil {
		t.Fatal(err)
	}
	host, stop := serveRestoredWake(t, book, nil)
	receiveRestoredWake(t, entered)
	newOwner := Subject{Program: `C:\new-wake.exe`, Account: "restored-account"}
	acquireSavedWake(t, book, newOwner)
	awaitFixtureWake(t, book)
	before, err := os.ReadFile(options.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
	receiveRestoredWake(t, cancelled)
	if id, _, err := book.HoldAwakeChecked(newOwner, "late connection"); id != "" || !errors.Is(err, errWakeHostStopped) {
		t.Fatalf("late hold: %q, %v", id, err)
	}
	if taken, released := system.counts(); taken != 1 || released != 0 {
		t.Fatalf("before drain: took %d, released %d", taken, released)
	}
	close(finish)
	stop()
	if taken, released := system.counts(); taken != 1 || released != 1 {
		t.Fatalf("after drain: took %d, released %d", taken, released)
	}
	if after, err := os.ReadFile(options.Path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("stopping changed saved leases: %v", err)
	}
}
