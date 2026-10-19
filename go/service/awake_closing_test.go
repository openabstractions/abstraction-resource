package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

func TestRestoredWakeRecheckCancelledAtInitialBookWait(t *testing.T) {
	for _, roster := range []string{"empty", "one lease"} {
		t.Run(roster, func(t *testing.T) {
			var system platformWake
			book := cardBook(t, card(120*gib), BookOptions{
				KeepSystemAwake: system.keep,
				Standing: func(context.Context, Subject, string, string) error {
					t.Error("a cancelled check reached Standing")
					return errors.New("fixture refused standing")
				},
			})
			if roster != "empty" {
				acquireSavedWake(t, book, restoredWakeOwner)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan struct{})
			finished := make(chan error, 1)
			func() {
				book.mu.Lock()
				defer book.mu.Unlock()
				go func() {
					close(started)
					finished <- book.RecheckChecked(ctx)
				}()
				receiveRestoredWake(t, started)
				cancel()
			}()
			if err := receiveRestoredWake(t, finished); !errors.Is(err, context.Canceled) {
				t.Fatalf("initial scan: %v", err)
			}
			if took, released := system.counts(); released != 0 || roster != "empty" && took != 1 {
				t.Fatalf("cancelled scan changed wake: took %d, released %d", took, released)
			}
		})
	}
}

// standingResultContext signals when RecheckChecked first checks the
// context after Standing returns. The test can then cancel under Book.mu.
type standingResultContext struct {
	context.Context
	returned atomic.Bool
	once     sync.Once
	observed chan struct{}
}

func (c *standingResultContext) Err() error {
	err := c.Context.Err()
	if c.returned.Load() {
		c.once.Do(func() { close(c.observed) })
	}
	return err
}

func TestRestoredWakeRecheckCancelledAtApplyBookWait(t *testing.T) {
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := &standingResultContext{Context: parent, observed: make(chan struct{})}
	entered, proceed := make(chan struct{}), make(chan struct{})
	var system platformWake
	book := cardBook(t, card(120*gib), BookOptions{
		KeepSystemAwake: system.keep,
		Standing: func(context.Context, Subject, string, string) error {
			close(entered)
			select {
			case <-proceed:
				ctx.returned.Store(true)
				return errors.New("fixture refused standing")
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	id := acquireSavedWake(t, book, restoredWakeOwner)
	finished := make(chan error, 1)
	go func() { finished <- book.RecheckChecked(ctx) }()
	receiveRestoredWake(t, entered)
	func() {
		book.mu.Lock()
		defer book.mu.Unlock()
		close(proceed)
		receiveRestoredWake(t, ctx.observed)
		cancel()
	}()
	if err := receiveRestoredWake(t, finished); !errors.Is(err, context.Canceled) {
		t.Fatalf("apply refusal: %v", err)
	}
	if rows := book.Leases(); len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("cancelled refusal changed lease: %+v", rows)
	}
	if took, released := system.counts(); took != 1 || released != 0 {
		t.Fatalf("cancelled refusal changed wake: took %d, released %d", took, released)
	}
	book.Release(restoredWakeOwner, id)
}

func TestRestoredWakeClosingStillReleasesAndSettlesRefusals(t *testing.T) {
	for _, ending := range []string{"release", "expire", "recheck", "renew"} {
		t.Run(ending, func(t *testing.T) {
			type refusalKey struct{}
			clock := &settableClock{now: time.Now()}
			checked, finish := make(chan struct{}), make(chan struct{})
			var system, display platformWake
			book := cardBook(t, card(120*gib), BookOptions{
				Now: clock.read, KeepSystemAwake: system.keep, KeepAwake: display.keep,
				Standing: func(ctx context.Context, _ Subject, _, _ string) error {
					if refused, explicit := ctx.Value(refusalKey{}).(bool); explicit {
						if refused {
							return errors.New("fixture refused standing")
						}
						return nil
					}
					close(checked)
					select {
					case <-finish:
					case <-t.Context().Done():
					}
					return ctx.Err()
				},
			})
			id := gpuLeases(t, book, restoredWakeOwner)
			_, endHold, err := book.HoldAwakeChecked(restoredWakeOwner, "fixture connection")
			if err != nil {
				t.Fatal(err)
			}
			var saved wire.Lease
			var cardID string
			for _, row := range book.Leases() {
				if row.ID == id {
					saved = row
				}
				if row.Resource == instrument.Card0 {
					cardID = row.ID
				}
			}
			host, stop := serveRestoredWake(t, book, nil)
			receiveRestoredWake(t, checked)
			if err := host.Close(); err != nil {
				t.Fatal(err)
			}
			endHold()
			awaitFixtureWake(t, book)
			if took, released := system.counts(); took != 1 || released != 1 {
				t.Fatalf("connection released while stopping: took %d, released %d", took, released)
			}
			permit := context.WithValue(t.Context(), refusalKey{}, false)
			if change := book.renew(permit, restoredWakeOwner, id); !change.Applied || change.Lease == nil || change.Lease.RenewBy != saved.RenewBy {
				t.Fatalf("late permit changed the renewal result: %+v", change)
			}
			refuse := context.WithValue(t.Context(), refusalKey{}, true)
			switch ending {
			case "release":
				if change := book.Release(restoredWakeOwner, cardID); !change.Applied {
					t.Fatal("card release was dropped")
				}
			case "expire":
				clock.set(clock.read().Add(2 * DefaultLifetime))
				book.Expire()
			case "recheck":
				if err := book.RecheckChecked(refuse); err != nil {
					t.Fatal(err)
				}
			case "renew":
				if change := book.renew(refuse, restoredWakeOwner, id); change.Applied {
					t.Fatalf("refused renewal applied: %+v", change)
				}
			}
			awaitFixtureWake(t, book)
			if took, released := display.counts(); took != 1 || released != 1 {
				t.Fatalf("display request survived %s: took %d, released %d", ending, took, released)
			}
			if took, _ := system.counts(); took != 1 {
				t.Fatalf("shutdown started another system request: %d starts", took)
			}
			close(finish)
			stop()
			if err := book.RecheckChecked(refuse); err != nil {
				t.Fatal(err)
			}
			if rows := book.Leases(); len(rows) != 0 {
				t.Fatalf("refusal after shutdown retained leases: %+v", rows)
			}
		})
	}
}

func TestRestoredWakeRefusalBegunBeforeHostStillApplies(t *testing.T) {
	type earlyKey struct{}
	entered, refuse := make(chan struct{}), make(chan struct{})
	serving, finish := make(chan struct{}), make(chan struct{})
	var system platformWake
	book := cardBook(t, card(120*gib), BookOptions{KeepSystemAwake: system.keep,
		Standing: func(ctx context.Context, _ Subject, _, _ string) error {
			if ctx.Value(earlyKey{}) == true {
				close(entered)
				select {
				case <-refuse:
					return errors.New("fixture refused standing")
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			close(serving)
			select {
			case <-finish:
			case <-ctx.Done():
			}
			return ctx.Err()
		},
	})
	acquireSavedWake(t, book, restoredWakeOwner)
	result := make(chan error, 1)
	go func() { result <- book.RecheckChecked(context.WithValue(t.Context(), earlyKey{}, true)) }()
	receiveRestoredWake(t, entered)
	_, stop := serveRestoredWake(t, book, nil)
	receiveRestoredWake(t, serving)
	close(refuse)
	if err := receiveRestoredWake(t, result); err != nil {
		t.Fatal(err)
	}
	if rows := book.Leases(); len(rows) != 0 {
		t.Fatalf("refusal begun before Serve left a lease: %+v", rows)
	}
	if took, released := system.counts(); took != 1 || released != 1 {
		t.Fatalf("old refusal: took %d, released %d", took, released)
	}
	close(finish)
	stop()
}

func TestRestoredWakeFailedDisplayStartStillReleasesSystem(t *testing.T) {
	var system platformWake
	book := cardBook(t, card(120*gib), BookOptions{
		KeepSystemAwake: system.keep,
		KeepAwake:       func(string) (func(), error) { return nil, errors.New("fixture display request failed") },
	})
	acquireSavedWake(t, book, restoredWakeOwner)
	if card := book.Acquire(t.Context(), restoredWakeOwner, &identity.Peer{}, instrument.Card0, gib, 0); card.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatalf("fixture card acquire: %+v", card)
	}
	if took, released := system.counts(); took != 1 || released != 1 {
		t.Fatalf("display failure retained system: took %d, released %d", took, released)
	}
}

func TestRestoredWakeCloseJoinsHeldDisplayOrConnectionCall(t *testing.T) {
	for _, kind := range []string{"display", "display error", "connection"} {
		t.Run(kind, func(t *testing.T) {
			ready, entered, proceed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			var platform platformWake
			failed := errors.New("fixture platform start failed")
			keep := func(why string) (func(), error) {
				close(entered)
				select {
				case <-proceed:
				case <-t.Context().Done():
					return nil, t.Context().Err()
				}
				if kind == "display error" {
					return nil, failed
				}
				return platform.keep(why)
			}
			options := BookOptions{Standing: func(context.Context, Subject, string, string) error {
				once.Do(func() { close(ready) })
				return nil
			}}
			if kind == "connection" {
				options.KeepSystemAwake = keep
			} else {
				options.KeepAwake = keep
			}
			book := cardBook(t, card(120*gib), options)
			if result := book.Acquire(t.Context(), restoredWakeOwner, &identity.Peer{}, instrument.Card0, gib, 0); result.Outcome != wire.AcquireOutcomeAcquired {
				t.Fatalf("fixture card acquire: %+v", result)
			}
			host := newRestoredWakeHost(t, book)
			stopping := make(chan struct{})
			host.OnStopped = func() { close(stopping) }
			served := make(chan error, 1)
			go func() { served <- host.Serve(t.Context()) }()
			receiveRestoredWake(t, ready)
			granted := make(chan wire.AcquireResult, 1)
			type holdResult struct {
				id  string
				err error
			}
			held := make(chan holdResult, 1)
			go func() {
				if kind == "connection" {
					id, _, err := book.HoldAwakeChecked(restoredWakeOwner, "fixture connection")
					held <- holdResult{id, err}
				} else {
					granted <- book.Acquire(t.Context(), restoredWakeOwner, &identity.Peer{}, ResourceAwake, 0, 0)
				}
			}()
			receiveRestoredWake(t, entered)
			closed := make(chan error, 1)
			go func() { closed <- host.Close() }()
			if err := receiveRestoredWake(t, closed); err != nil {
				t.Fatal(err)
			}
			receiveRestoredWake(t, stopping)
			select {
			case err := <-served:
				t.Fatalf("Serve returned before the admitted callback: %v", err)
			default:
			}
			close(proceed)
			if kind == "connection" {
				if result := receiveRestoredWake(t, held); result.id != "" || !errors.Is(result.err, errWakeHostStopped) {
					t.Fatalf("connection hold after stop: %+v", result)
				}
			} else if result := receiveRestoredWake(t, granted); result.Outcome != wire.AcquireOutcomeAcquired {
				t.Fatalf("lease granted before the close boundary: %+v", result)
			}
			if err := receiveRestoredWake(t, served); err != nil {
				t.Fatal(err)
			}
			want := 1
			if kind == "display error" {
				want = 0
			}
			if took, released := platform.counts(); took != want || released != want {
				t.Fatalf("finished %s: took %d, released %d, want %d each", kind, took, released, want)
			}
		})
	}
}
