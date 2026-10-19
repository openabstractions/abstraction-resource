package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

func TestLeaseWakeWorkDoesNotHoldBook(t *testing.T) {
	active := make(chan struct{})
	started, finishStart := make(chan struct{}), make(chan struct{})
	releasing, finishRelease := make(chan struct{}), make(chan struct{})
	var activeOnce sync.Once
	var refused atomic.Bool
	systemOwner := Subject{Program: `C:\fixture-wake-worker.exe`, Account: restoredWakeOwner.Account}
	book := cardBook(t, card(120*gib), BookOptions{
		Standing: func(_ context.Context, who Subject, _, _ string) error {
			activeOnce.Do(func() { close(active) })
			if who == systemOwner && refused.Load() {
				return errors.New("fixture lease was refused")
			}
			return nil
		},
		KeepSystemAwake: func(string) (func(), error) {
			close(started)
			select {
			case <-finishStart:
			case <-t.Context().Done():
				return nil, t.Context().Err()
			}
			return func() {
				close(releasing)
				select {
				case <-finishRelease:
				case <-t.Context().Done():
				}
			}, nil
		},
	})
	cardLease := book.Acquire(t.Context(), restoredWakeOwner, &identity.Peer{}, instrument.Card0, gib, 0)
	if cardLease.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatal(cardLease)
	}
	_, stop := serveRestoredWake(t, book, nil)
	receiveRestoredWake(t, active)
	acquired := make(chan wire.AcquireResult, 1)
	go func() {
		acquired <- book.Acquire(t.Context(), systemOwner, &identity.Peer{}, ResourceAwake, 0, 0)
	}()
	receiveRestoredWake(t, started)
	if got := receiveRestoredWake(t, acquired); got.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatal(got)
	}
	renew := func() {
		t.Helper()
		result := make(chan wire.LeaseChange, 1)
		go func() { result <- book.renew(t.Context(), restoredWakeOwner, cardLease.Lease.ID) }()
		if got := receiveRestoredWake(t, result); !got.Applied {
			t.Fatal(got)
		}
	}
	renew()
	close(finishStart)
	awaitFixtureWake(t, book)
	refused.Store(true)
	checked := make(chan error, 1)
	go func() { checked <- book.RecheckChecked(t.Context()) }()
	receiveRestoredWake(t, releasing)
	if holds := book.AwakeHolds(); len(holds) != 0 {
		t.Fatalf("refused wake is still listed: %v", holds)
	}
	select {
	case err := <-checked:
		t.Fatalf("checked revoke returned before release: %v", err)
	default:
	}
	renew()
	close(finishRelease)
	if err := receiveRestoredWake(t, checked); err != nil {
		t.Fatal(err)
	}
	stop()
}

func TestLeaseWakeHoldWaitsForItsOwnAttempt(t *testing.T) {
	for _, step := range []string{"older start", "older release", "older failure"} {
		t.Run(step, func(t *testing.T) {
			active := make(chan struct{})
			firstStart, finishFirst := make(chan struct{}), make(chan struct{})
			firstRelease, finishRelease := make(chan struct{}), make(chan struct{})
			ownStart, finishOwn := make(chan struct{}), make(chan struct{})
			ownRelease := make(chan struct{})
			var ready sync.Once
			var calls atomic.Int32
			before := errors.New("fixture older wake request failed")
			book := cardBook(t, card(120*gib), BookOptions{
				Standing: func(context.Context, Subject, string, string) error {
					ready.Do(func() { close(active) })
					return nil
				},
				KeepSystemAwake: func(string) (func(), error) {
					switch calls.Add(1) {
					case 1:
						close(firstStart)
						select {
						case <-finishFirst:
						case <-t.Context().Done():
							return nil, t.Context().Err()
						}
						if step == "older failure" {
							return nil, before
						}
						return func() {
							close(firstRelease)
							select {
							case <-finishRelease:
							case <-t.Context().Done():
							}
						}, nil
					case 2:
						close(ownStart)
						select {
						case <-finishOwn:
						case <-t.Context().Done():
							return nil, t.Context().Err()
						}
						return func() { close(ownRelease) }, nil
					default:
						return nil, errors.New("unexpected extra fixture wake attempt")
					}
				},
			})
			if got := book.Acquire(t.Context(), restoredWakeOwner, &identity.Peer{}, instrument.Card0, gib, 0); got.Outcome != wire.AcquireOutcomeAcquired {
				t.Fatal(got)
			}
			_, stop := serveRestoredWake(t, book, nil)
			receiveRestoredWake(t, active)
			older := Subject{Program: `C:\fixture-prior-system-owner.exe`, Account: restoredWakeOwner.Account}
			lease := acquireSavedWake(t, book, older)
			receiveRestoredWake(t, firstStart)
			releaseOlder := func() {
				t.Helper()
				if got := book.Release(older, lease); !got.Applied {
					t.Fatal(got)
				}
			}
			if step == "older release" {
				close(finishFirst)
				awaitFixtureWake(t, book)
				releaseOlder()
				receiveRestoredWake(t, firstRelease)
			}

			type answer struct {
				id      string
				release func()
				err     error
			}
			result := make(chan answer, 1)
			go func() {
				id, release, err := book.HoldAwakeChecked(restoredWakeOwner, "fixture checked hold")
				result <- answer{id, release, err}
			}()
			for {
				book.mu.Lock()
				if len(book.wake.holds) == 1 {
					book.mu.Unlock()
					break
				}
				changed := book.nextWakeChange()
				book.mu.Unlock()
				receiveRestoredWake(t, changed)
			}
			pending := func() {
				t.Helper()
				select {
				case got := <-result:
					t.Fatalf("checked hold returned before its own attempt: %+v", got)
				default:
				}
			}
			pending()
			switch step {
			case "older start":
				close(finishFirst)
				awaitFixtureWake(t, book)
				pending()
				select {
				case <-firstRelease:
					t.Fatal("the older owner's live lease lost its request")
				default:
				}
				releaseOlder()
				receiveRestoredWake(t, firstRelease)
			case "older failure":
				releaseOlder()
				close(finishFirst)
			}
			if step != "older failure" {
				select {
				case <-ownStart:
					t.Fatal("a second system request started before the first finished releasing")
				default:
				}
				close(finishRelease)
			}
			receiveRestoredWake(t, ownStart)
			pending()
			close(finishOwn)
			got := receiveRestoredWake(t, result)
			if got.err != nil || got.id == "" || got.release == nil {
				t.Fatalf("new request did not satisfy its checked hold: %+v", got)
			}
			got.release()
			receiveRestoredWake(t, ownRelease)
			stop()
		})
	}
}
