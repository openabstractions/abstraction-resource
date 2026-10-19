package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

func TestNonCardWakeSystemLifetimeAndRevocation(t *testing.T) {
	now := time.Now()
	system, display := &platformWake{}, &platformWake{}
	permit := true
	book := cardBook(t, card(120*gib), BookOptions{Now: func() time.Time { return now },
		KeepSystemAwake: system.keep, KeepAwake: display.keep,
		Standing: func(context.Context, Subject, string, string) error {
			if !permit {
				return errors.New("revoked")
			}
			return nil
		}})
	who := Subject{Program: `C:\download.exe`, Account: "account"}
	take := func() string {
		result := book.Acquire(context.Background(), who, &identity.Peer{}, ResourceAwake, 0, 0)
		if result.Outcome != wire.AcquireOutcomeAcquired {
			t.Fatal(result.Outcome)
		}
		return result.Lease.ID
	}
	first, second := take(), take()
	if taken, released := system.counts(); taken != 1 || released != 0 {
		t.Fatal(taken, released)
	}
	if taken, _ := display.counts(); taken != 0 {
		t.Fatal("non-card wake required display")
	}
	book.Release(who, first)
	if _, released := system.counts(); released != 0 {
		t.Fatal("first release ended shared request")
	}
	book.Release(who, second)
	if _, released := system.counts(); released != 1 {
		t.Fatal("last release retained system request")
	}
	take()
	permit = false
	book.Recheck(context.Background())
	if taken, released := system.counts(); taken != 2 || released != 2 {
		t.Fatal("revoke", taken, released)
	}
	permit = true
	take()
	now = now.Add(2 * DefaultLifetime)
	book.Expire()
	if taken, released := system.counts(); taken != 3 || released != 3 {
		t.Fatal("expiry", taken, released)
	}
}

func TestCardWakeKeepsDisplayAndReturnsToSystem(t *testing.T) {
	system, display := &platformWake{}, &platformWake{}
	book := cardBook(t, card(120*gib), BookOptions{KeepSystemAwake: system.keep, KeepAwake: display.keep})
	who := Subject{Program: `C:\render.exe`, Account: "account"}
	book.Acquire(context.Background(), who, &identity.Peer{}, ResourceAwake, 0, 0)
	card := book.Acquire(context.Background(), who, &identity.Peer{}, instrument.Card0, gib, 0)
	if card.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatal(card.Outcome)
	}
	if taken, released := display.counts(); taken != 1 || released != 0 {
		t.Fatal("display pair", taken, released)
	}
	if taken, released := system.counts(); taken != 1 || released != 1 {
		t.Fatal("system to display", taken, released)
	}
	book.Release(who, card.Lease.ID)
	if taken, released := display.counts(); taken != 1 || released != 1 {
		t.Fatal("card ended", taken, released)
	}
	if taken, released := system.counts(); taken != 2 || released != 1 {
		t.Fatal("display to system", taken, released)
	}
}

func TestLegacyConnectionWakeBookKeepsOriginalSubject(t *testing.T) {
	system := &platformWake{}
	book := cardBook(t, card(120*gib), BookOptions{KeepSystemAwake: system.keep})
	who := Subject{Program: `C:\caller.exe`, Account: "original-account"}
	id, release, err := book.HoldAwakeChecked(who, "download")
	if err != nil {
		t.Fatal(err)
	}
	rows := book.AwakeHolds()
	if len(rows) != 1 || rows[0].Program != who.Program || rows[0].Account != who.Account || rows[0].Lease != id {
		t.Fatal(rows)
	}
	book.Expire()
	if _, released := system.counts(); released != 0 {
		t.Fatal("connection hold expired")
	}
	release()
	release()
	if taken, released := system.counts(); taken != 1 || released != 1 {
		t.Fatal(taken, released)
	}
	if len(book.AwakeHolds()) != 0 {
		t.Fatal("connection cleanup retained lease")
	}
}

func TestLegacyConnectionWakePreservesPlatformRefusal(t *testing.T) {
	refusal := errors.New("platform denied the request")
	book := cardBook(t, card(120*gib), BookOptions{KeepSystemAwake: func(string) (func(), error) { return nil, refusal }})
	id, _, err := book.HoldAwakeChecked(Subject{Program: `C:\caller.exe`}, "download")
	if id != "" || !errors.Is(err, refusal) || len(book.AwakeHolds()) != 0 {
		t.Fatal(id, err, book.AwakeHolds())
	}
}

type removalWakeHold struct {
	id      string
	release func()
	err     error
}

func TestAwakeRemovalReservationWaitsBeforeBothConnectionHolds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		system := &platformWake{}
		book := cardBook(t, card(120*gib), BookOptions{KeepSystemAwake: system.keep})
		who := asker()
		finish, removed := pauseRemoval(t, book, ResourceAwake)
		defer finish()
		checked, legacy := make(chan removalWakeHold, 1), make(chan removalWakeHold, 1)
		go func() {
			id, release, err := book.HoldAwakeChecked(who, "checked connection")
			checked <- removalWakeHold{id, release, err}
		}()
		go func() {
			id, release := book.HoldAwake(who, "record-only connection")
			legacy <- removalWakeHold{id: id, release: release}
		}()
		synctest.Wait()
		if rows := book.AwakeHolds(); len(rows) != 0 || len(checked)+len(legacy) != 0 {
			t.Fatal("a hold completed or was recorded during removal", rows)
		}
		if taken, released := system.counts(); taken != 0 || released != 0 {
			t.Fatal("a platform request started during removal", taken, released)
		}
		finish()
		if err := <-removed; err != nil {
			t.Fatal(err)
		}
		a, b := <-checked, <-legacy
		if a.err != nil || a.id == "" || b.id == "" || a.id == b.id || len(book.AwakeHolds()) != 2 {
			t.Fatal(a.id, a.err, b.id, book.AwakeHolds())
		}
		a.release()
		b.release()
		if taken, released := system.counts(); taken != 1 || released != 1 || len(book.AwakeHolds()) != 0 {
			t.Fatal(taken, released, book.AwakeHolds())
		}
	})
}

func TestAwakeRemovalReservationDoesNotMoveCheckedHoldToSuccessor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		system := &platformWake{}
		book := cardBook(t, card(120*gib), BookOptions{KeepSystemAwake: system.keep})
		host := removalFixtureHost(t, book)
		finish, removed := pauseRemoval(t, book, ResourceAwake)
		defer finish()
		result := make(chan removalWakeHold, 1)
		go func() {
			id, release, err := book.HoldAwakeChecked(asker(), "old connection")
			result <- removalWakeHold{id, release, err}
		}()
		synctest.Wait()
		if len(result) != 0 || len(book.AwakeHolds()) != 0 {
			t.Fatal("old host admitted the hold during removal")
		}
		if err := host.Close(); err != nil {
			t.Fatal(err)
		}
		book.finishWakeHost(host)
		removalFixtureHost(t, book)
		if got := <-result; got.id != "" || !errors.Is(got.err, errWakeHostStopped) {
			t.Fatal(got.id, got.err)
		}
		finish()
		if err := <-removed; err != nil {
			t.Fatal(err)
		}
		if taken, released := system.counts(); taken != 0 || released != 0 || len(book.AwakeHolds()) != 0 {
			t.Fatal(taken, released, book.AwakeHolds())
		}
	})
}

func TestAwakeRemovalReservationPreservesTransientWakeFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		system := &platformWake{}
		refusal := errors.New("platform request unavailable")
		var attempts atomic.Int32
		book := cardBook(t, card(120*gib), BookOptions{KeepSystemAwake: func(reason string) (func(), error) {
			if attempts.Add(1) == 1 {
				return nil, refusal
			}
			return system.keep(reason)
		}})
		finish, removed := pauseRemoval(t, book, ResourceAwake)
		defer finish()
		result := make(chan removalWakeHold, 1)
		go func() {
			id, release, err := book.HoldAwakeChecked(asker(), "connection")
			result <- removalWakeHold{id, release, err}
		}()
		synctest.Wait()
		if attempts.Load() != 0 || len(result) != 0 {
			t.Fatal("a checked hold reached the platform during removal")
		}
		finish()
		if err := <-removed; err != nil {
			t.Fatal(err)
		}
		if got := <-result; got.id != "" || !errors.Is(got.err, refusal) || len(book.AwakeHolds()) != 0 {
			t.Fatal(got.id, got.err, book.AwakeHolds())
		}
		id, release, err := book.HoldAwakeChecked(asker(), "new connection")
		if err != nil || id == "" || attempts.Load() != 2 {
			t.Fatal(id, err, attempts.Load())
		}
		release()
		if taken, released := system.counts(); taken != 1 || released != 1 || len(book.AwakeHolds()) != 0 {
			t.Fatal(taken, released, book.AwakeHolds())
		}
	})
}
