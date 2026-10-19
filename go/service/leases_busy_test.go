package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

// A holder busy with a request refuses with the reason word busy:request,
// and the asker reads exactly "refused: busy:request" in asked (RES-L3). A
// holder built before the word answers the legacy sentence; the book records
// the word for it too.
func TestBusyHolderRefusalReadsTheReasonWord(t *testing.T) {
	for _, reason := range []string{reasonBusyRequest, legacyBusyReason} {
		t.Run(reason, func(t *testing.T) {
			in := card(120 * gib)
			book := cardBook(t, in, BookOptions{})
			newHolder(t, book, in, "lm", 100*gib, func(h *holder) { h.refuse = reason })
			result := book.Acquire(context.Background(), asker(), boundPeer(), instrument.Card0, 60*gib, 2000)
			if result.Outcome != wire.AcquireOutcomeHoldersRefused {
				t.Fatalf("a busy holder read %s", result.Outcome)
			}
			if len(result.Asked) != 1 || result.Asked[0].Answer != AnswerRefused+": "+reasonBusyRequest {
				t.Fatalf("asked %+v, want one %q", result.Asked, AnswerRefused+": "+reasonBusyRequest)
			}
		})
	}
}

func TestRemovalReservationIsolatesResourcesAndWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var direct, delegated atomic.Int32
		who := asker()
		book := cardBook(t, card(100*gib), BookOptions{
			Hold: func(_ context.Context, _ *identity.Peer, _, resource string) error {
				if resource == instrument.Card0 {
					direct.Add(1)
				}
				return nil
			},
			Standing: func(_ context.Context, subject Subject, action, resource string) error {
				if subject.same(who) && action == ActionHold && resource == instrument.Card0 {
					delegated.Add(1)
				}
				return nil
			},
		})
		unrelated := book.Acquire(t.Context(), who, boundPeer(), ResourceAwake, 0, 0)
		if unrelated.Outcome != wire.AcquireOutcomeAcquired {
			t.Fatal(unrelated)
		}
		finish, removed := pauseRemoval(t, book, instrument.Card0)
		defer finish()
		if busy, err := book.WithNoLease(instrument.Card0, func() error {
			return errors.New("duplicate removal entered its effect")
		}); !busy || err != nil {
			t.Fatal(busy, err)
		}
		if !book.Renew(who, unrelated.Lease.ID).Applied || !book.Release(who, unrelated.Lease.ID).Applied {
			t.Fatal("an unrelated lease could not be maintained during removal")
		}
		if busy, err := book.WithNoLease(ResourceAwake, func() error { return nil }); busy || err != nil {
			t.Fatal("an unrelated removal did not finish", busy, err)
		}
		free := book.AcquireFree(t.Context(), who, boundPeer(), instrument.Card0, gib)
		if free.Outcome != wire.AcquireFreeOutcomeHeld || free.Lease != nil {
			t.Fatal(free)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		directResult, delegatedResult := make(chan wire.AcquireResult, 1), make(chan wire.AcquireResult, 1)
		go func() { directResult <- book.Acquire(ctx, who, boundPeer(), instrument.Card0, gib, 0) }()
		go func() {
			delegatedResult <- book.acquireFor(t.Context(), who, askerNamed("controller"), identity.Process{}, instrument.Card0, gib, 0)
		}()
		synctest.Wait()
		if direct.Load() != 1 || delegated.Load() != 0 || len(delegatedResult)+len(directResult) != 0 {
			t.Fatal("a waiting acquisition decided or returned during removal")
		}
		cancel()
		if result := <-directResult; result.Outcome != wire.AcquireOutcomeUnavailable || result.Lease != nil {
			t.Fatal(result)
		}
		// Finishing the removal wakes the other waiter without publishing
		// a lease for the cancelled call.
		finish()
		if err := <-removed; err != nil {
			t.Fatal(err)
		}
		if result := <-delegatedResult; result.Outcome != wire.AcquireOutcomeAcquired || result.Lease == nil || delegated.Load() != 1 {
			t.Fatal(result, delegated.Load())
		}
		if live := book.Leases(); len(live) != 1 || live[0].Resource != instrument.Card0 {
			t.Fatal(live)
		}
	})
}

func TestRemovalReservationRestartsAfterAnInterveningReading(t *testing.T) {
	for _, tt := range []struct {
		name  string
		err   error
		want  wire.AcquireOutcome
		reads int
	}{
		{"refused", errors.New("hold refused"), wire.AcquireOutcomeNotPermitted, 1},
		{"measurement_changed", nil, wire.AcquireOutcomeInsufficient, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var decisions atomic.Int32
				in := &grantGateInstrument{in: card(100 * gib), entered: make(chan struct{}), proceed: make(chan struct{})}
				book, err := OpenBook(BookOptions{Table: NewTable(in, nil, time.Nanosecond),
					Hold: func(context.Context, *identity.Peer, string, string) error {
						if decisions.Add(1) == 1 {
							return nil
						}
						return tt.err
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				result := make(chan wire.AcquireResult, 1)
				go func() { result <- book.Acquire(t.Context(), asker(), boundPeer(), instrument.Card0, gib, 0) }()
				<-in.entered
				finish, removed := pauseRemoval(t, book, instrument.Card0)
				defer finish()
				close(in.proceed)
				synctest.Wait()
				if len(result) != 0 || decisions.Load() != 1 || len(book.Leases()) != 0 {
					t.Fatal("acquisition returned, decided or granted with removal still in effect")
				}
				in.in.mu.Lock()
				in.in.cap = gib / 2
				in.in.mu.Unlock()
				finish()
				if err := <-removed; err != nil {
					t.Fatal(err)
				}
				if got := <-result; got.Outcome != tt.want || got.Lease != nil || decisions.Load() != 2 {
					t.Fatal(got, decisions.Load())
				}
				in.in.mu.Lock()
				reads := in.in.reads
				in.in.mu.Unlock()
				if reads != tt.reads {
					t.Fatalf("read count = %d, want %d", reads, tt.reads)
				}
			})
		})
	}
}

func TestRemovalReservationReleasesOnErrorAndPanic(t *testing.T) {
	book := cardBook(t, card(100*gib), BookOptions{})
	resource := instrument.Card0
	failure := errors.New("removal stopped")
	if busy, err := book.WithNoLease(resource, func() error { return failure }); busy || err != failure {
		t.Fatal(busy, err)
	}
	func() {
		defer func() {
			if got := recover(); got != failure {
				t.Fatalf("effect panic = %v, want %v", got, failure)
			}
		}()
		_, _ = book.WithNoLease(resource, func() error { panic(failure) })
	}()
	got := book.AcquireFree(t.Context(), asker(), boundPeer(), resource, gib)
	if got.Outcome != wire.AcquireFreeOutcomeAcquired || got.Lease == nil {
		t.Fatal(got)
	}
	if busy, err := book.WithNoLease(resource, func() error { return failure }); !busy || err != nil {
		t.Fatal("a live lease did not stop removal", busy, err)
	}
}

func TestRemovalReservationCancelsAcquireOnHostClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		book := cardBook(t, card(100*gib), BookOptions{})
		host := removalFixtureHost(t, book)
		finish, removed := pauseRemoval(t, book, instrument.Card0)
		defer finish()
		result := make(chan wire.AcquireResult, 1)
		go func() { result <- book.Acquire(host.ctx, asker(), boundPeer(), instrument.Card0, gib, 0) }()
		synctest.Wait()
		if len(result) != 0 {
			t.Fatal("acquisition returned with removal still in effect")
		}
		if err := host.Close(); err != nil {
			t.Fatal(err)
		}
		if got := <-result; got.Outcome != wire.AcquireOutcomeUnavailable || got.Lease != nil {
			t.Fatal(got)
		}
		finish()
		if err := <-removed; err != nil {
			t.Fatal(err)
		}
		if live := book.Leases(); len(live) != 0 {
			t.Fatal(live)
		}
	})
}

func TestRemovalReservationExpiresRestoredLeaseBeforeAnEarlierClockReading(t *testing.T) {
	for _, resource := range []struct {
		name string
		key  string
	}{
		{"digest", "sha256:" + strings.Repeat("a", 64)},
		{"awake", ResourceAwake},
	} {
		for _, save := range []struct {
			name string
			fail bool
		}{
			{"slow_save", false},
			{"failed_save", true},
		} {
			t.Run(resource.name+"/"+save.name, func(t *testing.T) {
				at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
				clock := &settableClock{now: at}
				path := filepath.Join(t.TempDir(), "leases.json")
				options := BookOptions{Now: clock.read, Path: path, Lifetime: time.Minute}
				who := asker()
				seed := cardBook(t, card(100*gib), options)
				initial := seed.Acquire(t.Context(), who, boundPeer(), resource.key, 0, 0)
				if initial.Outcome != wire.AcquireOutcomeAcquired || initial.Lease == nil {
					t.Fatal(initial)
				}
				oldID := initial.Lease.ID
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				wake := &platformWake{}
				var checked atomic.Int32
				options.KeepSystemAwake = wake.keep
				options.Standing = func(context.Context, Subject, string, string) error {
					checked.Add(1)
					return nil
				}
				book := cardBook(t, card(100*gib), options)
				book.mu.Lock()
				loaded := book.leases[oldID]
				restored := loaded != nil && loaded.restored && loaded.RenewBy.Equal(at.Add(time.Minute))
				book.mu.Unlock()
				if !restored {
					t.Fatal("fixture did not load the saved lease")
				}
				synctest.Test(t, func(t *testing.T) {
					host := removalFixtureHost(t, book)
					writing, saved := make(chan struct{}), make(chan struct{})
					var resume sync.Once
					finishSave := func() { resume.Do(func() { close(saved) }) }
					defer finishSave()
					book.mu.Lock()
					book.saves.write = func(target string, data []byte) {
						close(writing)
						<-saved
						if !save.fail {
							writeLeaseFile(target, data)
						}
					}
					book.mu.Unlock()
					clock.set(at.Add(2 * time.Minute))
					finish, removed := pauseRemoval(t, book, resource.key)
					defer finish()
					<-writing
					clock.set(at.Add(time.Second))
					if got := book.Renew(who, oldID); got.Applied {
						t.Fatal("renewal returned the expired saved lease", got)
					}
					if err := book.RecheckChecked(t.Context()); err != nil {
						t.Fatal(err)
					}
					if live := book.Leases(); len(live) != 0 || checked.Load() != 0 {
						t.Fatal("recheck found the expired saved lease", live, checked.Load())
					}
					if taken, released := wake.counts(); taken != 0 || released != 0 {
						t.Fatal("the expired lease changed the wake request", taken, released)
					}
					if got := book.AcquireFree(t.Context(), who, boundPeer(), resource.key, 0); got.Outcome != wire.AcquireFreeOutcomeHeld || got.Lease != nil {
						t.Fatal(got)
					}
					finish()
					if err := <-removed; err != nil {
						t.Fatal(err)
					}
					if got := book.Renew(who, oldID); got.Applied {
						t.Fatal("renewal after removal returned the expired saved lease", got)
					}
					finishSave()
					if err := host.Close(); err != nil {
						t.Fatal(err)
					}
					book.finishWakeHost(host)
					book.mu.Lock()
					book.saves.write = nil
					book.mu.Unlock()
				})
				if save.fail {
					unchanged, err := os.ReadFile(path)
					if err != nil || string(unchanged) != string(before) {
						t.Fatal("fixture did not preserve the predecessor on failed save", err)
					}
					// The crash-table expiry case assumes the saved deadline
					// has passed at restart. Q124 owns a backward restart.
					clock.set(at.Add(2 * time.Minute))
				}
				reopened := cardBook(t, card(100*gib), options)
				if live := reopened.Leases(); len(live) != 0 {
					t.Fatal("restarted book retained an expired lease", live)
				}
			})
		}
	}
}

func removalFixtureHost(t *testing.T, book *Book) *Host {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	host := &Host{listener: &admissionFixtureListener{closed: make(chan struct{})},
		ctx: ctx, cancel: cancel, wakeClosing: make(chan struct{})}
	t.Cleanup(func() {
		_ = host.Close()
		book.finishWakeHost(host)
	})
	if err := book.startWakeHost(host); err != nil {
		t.Fatal(err)
	}
	return host
}

func pauseRemoval(t *testing.T, book *Book, resource string) (finish func(), removed <-chan error) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	go func() {
		busy, err := book.WithNoLease(resource, func() error {
			close(entered)
			<-release
			return nil
		})
		if busy {
			err = errors.New("removal unexpectedly busy")
		}
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatal("removal did not enter its effect", err)
	}
	var once sync.Once
	return func() { once.Do(func() { close(release) }) }, result
}
