package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

func TestRestoredWakeSuccessorDiscardsOldRefusal(t *testing.T) {
	var id string
	options := savedWakeBook(t, func(book *Book) { id = acquireSavedWake(t, book, restoredWakeOwner) })
	lookups := make(chan chan error, 4)
	options.Standing = func(ctx context.Context, _ Subject, _, _ string) error {
		decision := make(chan error, 1)
		select {
		case lookups <- decision:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case err := <-decision:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var system platformWake
	effects := make(chan struct{}, 2)
	options.KeepSystemAwake = func(why string) (func(), error) {
		release, err := system.keep(why)
		effects <- struct{}{}
		return release, err
	}
	book, err := OpenBook(options)
	if err != nil {
		t.Fatal(err)
	}
	saved := book.Leases()[0]
	before, err := os.ReadFile(options.Path)
	if err != nil {
		t.Fatal(err)
	}
	_, stopPrevious := serveRestoredWake(t, book, nil)
	receiveRestoredWake(t, lookups) <- nil
	receiveRestoredWake(t, effects)
	rechecked := make(chan error, 1)
	go func() { rechecked <- book.RecheckChecked(t.Context()) }()
	oldRecheck := receiveRestoredWake(t, lookups)
	renewed := make(chan wire.LeaseChange, 1)
	go func() { renewed <- book.renew(t.Context(), restoredWakeOwner, id) }()
	oldRenew := receiveRestoredWake(t, lookups)
	stopPrevious()
	_, stopSuccessor := serveRestoredWake(t, book, nil)
	successor := receiveRestoredWake(t, lookups)
	refused := errors.New("fixture refused standing in the previous host")
	oldRecheck <- refused
	oldRenew <- refused
	if err := receiveRestoredWake(t, rechecked); !errors.Is(err, ErrPolicyUnavailable) {
		t.Fatalf("old refusal: %v", err)
	}
	if result := receiveRestoredWake(t, renewed); !result.Applied || result.Lease == nil || result.Lease.RenewBy != saved.RenewBy {
		t.Fatalf("old renewal did not retain the saved lease: %+v", result)
	}
	if rows := book.Leases(); len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("previous host changed successor's lease: %+v", rows)
	}
	if after, err := os.ReadFile(options.Path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("previous host changed saved leases: %v", err)
	}
	if took, released := system.counts(); took != 1 || released != 1 {
		t.Fatalf("before successor permitted: took %d, released %d", took, released)
	}
	successor <- nil
	receiveRestoredWake(t, effects)
	stopSuccessor()
	if took, released := system.counts(); took != 2 || released != 2 {
		t.Fatalf("after successor permitted: took %d, released %d", took, released)
	}
}

func TestRestoredWakeCloseSealsBetweenPlatformStarts(t *testing.T) {
	var system, display platformWake
	var armed atomic.Bool
	entered, proceed := make(chan struct{}), make(chan struct{})
	serving := make(chan struct{})
	releaseStartup := make(chan struct{})
	var ready sync.Once
	beforeAdmission := errors.New("fixture wake request deferred until armed")
	book := cardBook(t, card(120*gib), BookOptions{
		Standing: func(context.Context, Subject, string, string) error {
			ready.Do(func() { close(serving) })
			select {
			case <-releaseStartup:
			case <-t.Context().Done():
			}
			return nil
		},
		KeepSystemAwake: func(why string) (func(), error) {
			if !armed.Load() {
				return nil, beforeAdmission
			}
			close(entered)
			select {
			case <-proceed:
				return system.keep(why)
			case <-t.Context().Done():
				return nil, t.Context().Err()
			}
		},
		KeepAwake: func(why string) (func(), error) {
			if !armed.Load() {
				return nil, beforeAdmission
			}
			return display.keep(why)
		},
	})
	if result := book.Acquire(t.Context(), restoredWakeOwner, &identity.Peer{}, instrument.Card0, gib, 0); result.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatalf("fixture card acquire: %+v", result)
	}
	systemOnly := Subject{Program: `C:\fixture-system.exe`, Account: restoredWakeOwner.Account}
	acquireSavedWake(t, book, systemOnly)
	host := newRestoredWakeHost(t, book)
	stopped := make(chan struct{})
	host.OnStopped = func() { close(stopped) }
	served := make(chan error, 1)
	go func() { served <- host.Serve(t.Context()) }()
	receiveRestoredWake(t, serving)
	rejected := newRestoredWakeHost(t, book)
	rejectedServe := make(chan error, 1)
	go func() { rejectedServe <- rejected.Serve(t.Context()) }()
	if err := receiveRestoredWake(t, rejectedServe); err == nil {
		t.Fatal("a second Host was admitted to an owned Book")
	}
	other := newRestoredWakeHost(t, book)
	armed.Store(true)
	acquired := make(chan wire.AcquireResult, 1)
	go func() {
		acquired <- book.Acquire(t.Context(), systemOnly, &identity.Peer{}, ResourceAwake, 0, 0)
	}()
	receiveRestoredWake(t, entered)
	otherClosed := make(chan error, 1)
	go func() { otherClosed <- other.Close() }()
	if err := receiveRestoredWake(t, otherClosed); err != nil {
		t.Fatalf("pre-Serve Host close: %v", err)
	}
	otherServed := make(chan error, 1)
	go func() { otherServed <- other.Serve(t.Context()) }()
	if err := receiveRestoredWake(t, otherServed); err != nil {
		t.Fatalf("pre-Serve Host startup: %v", err)
	}
	if err := host.ctx.Err(); err != nil {
		t.Fatalf("closing another Host cancelled the serving owner: %v", err)
	}

	closed := make(chan error, 1)
	go func() { closed <- host.Close() }()
	if err := receiveRestoredWake(t, closed); err != nil {
		t.Fatal(err)
	}
	receiveRestoredWake(t, host.ctx.Done())
	receiveRestoredWake(t, stopped)
	acquireSavedWake(t, book, restoredWakeOwner)
	select {
	case err := <-served:
		t.Fatalf("Serve returned while the admitted platform call was held: %v", err)
	default:
	}
	if took, released := system.counts(); took != 0 || released != 0 {
		t.Fatalf("in-flight system request counted before its result: took %d, released %d", took, released)
	}
	close(proceed)
	close(releaseStartup)
	if result := receiveRestoredWake(t, acquired); result.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatalf("lease granted before the close boundary: %+v", result)
	}
	if err := receiveRestoredWake(t, served); err != nil {
		t.Fatal(err)
	}
	if took, released := system.counts(); took != 1 || released != 1 {
		t.Fatalf("in-flight system request: took %d, released %d", took, released)
	}
	if took, _ := display.counts(); took != 0 {
		t.Fatalf("display setter started after the close seal %d time(s)", took)
	}
}

func TestRestoredWakeSuccessorChecksGrantsMadeWhileStopped(t *testing.T) {
	type renewalKey struct{}
	var system, display platformWake
	var afterStop atomic.Bool
	lookups := make(chan struct{}, 8)
	book := cardBook(t, card(120*gib), BookOptions{
		KeepSystemAwake: system.keep,
		KeepAwake:       display.keep,
		Standing: func(ctx context.Context, who Subject, _, _ string) error {
			if ctx.Value(renewalKey{}) == true && who == restoredWakeOwner {
				return nil
			}
			lookups <- struct{}{}
			if afterStop.Load() {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		},
	})
	wake := gpuLeases(t, book, restoredWakeOwner)
	var cardID string
	for _, row := range book.Leases() {
		if row.Resource == instrument.Card0 {
			cardID = row.ID
		}
	}
	_, stopPrevious := serveRestoredWake(t, book, nil)
	receiveRestoredWake(t, lookups)
	stopPrevious()
	for len(lookups) > 0 {
		<-lookups
	}
	afterStop.Store(true)
	gapOwner := Subject{Program: `C:\fixture-gap.exe`, Account: restoredWakeOwner.Account}
	acquireSavedWake(t, book, gapOwner)
	_, stopSuccessor := serveRestoredWake(t, book, nil)
	receiveRestoredWake(t, lookups)
	renewal := context.WithValue(t.Context(), renewalKey{}, true)
	for _, id := range []string{cardID, wake} {
		if change := book.renew(renewal, restoredWakeOwner, id); !change.Applied {
			t.Fatalf("renewal in successor: %+v", change)
		}
	}
	awaitFixtureWake(t, book)
	if took, _ := system.counts(); took != 0 {
		t.Fatalf("unchecked lease granted during stop took %d system requests", took)
	}
	if took, released := display.counts(); took != 2 || released != 1 {
		t.Fatalf("separately approved display pair: took %d, released %d", took, released)
	}
	stopSuccessor()
}
