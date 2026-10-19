package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	rights "github.com/openabstractions/abstraction-rights/go"
	rightswire "github.com/openabstractions/abstraction-rights/go/abstraction/rights/api"
	"github.com/openabstractions/abstraction-watch/go"
)

func TestRestoredWakeCheckedRightsRevokeAcrossHostStop(t *testing.T) {
	for _, phase := range []string{"active", "stopping", "stopped"} {
		t.Run(phase, func(t *testing.T) {
			state := t.TempDir()
			who := Subject{Program: filepath.Join(state, "wake-owner.exe"), Account: "S-1-5-21-7-1001"}
			if err := os.WriteFile(who.Program, []byte("lease owner stand-in"), 0o600); err != nil {
				t.Fatal(err)
			}
			policy, err := rights.LoadDecisionPolicy(filepath.Join(state, "rights.json"), []string{ActionHold})
			if err != nil {
				t.Fatal(err)
			}
			subject := rightswire.Subject{Account: who.Account, Program: who.Program}
			if err := policy.Set(subject, ActionHold, ResourceAwake, true); err != nil {
				t.Fatal(err)
			}
			decide := func(ctx context.Context, action, resource string) error {
				d := policy.DecideContext(ctx, subject, action, resource)
				switch d.Outcome {
				case rightswire.DecisionOutcomePermitted:
					return nil
				case rightswire.DecisionOutcomeDenied, rightswire.DecisionOutcomeNotGranted:
					return errors.New(d.Outcome.String())
				default:
					return ErrPolicyUnavailable
				}
			}
			var calls atomic.Int32
			startup, endStartup := make(chan struct{}), make(chan struct{})
			releasing, endRelease := make(chan struct{}), make(chan struct{})
			var platform platformWake
			book := cardBook(t, card(120*gib), BookOptions{
				Hold: func(ctx context.Context, _ *identity.Peer, action, resource string) error {
					return decide(ctx, action, resource)
				},
				Standing: func(ctx context.Context, got Subject, action, resource string) error {
					if got != who {
						t.Errorf("unexpected Standing subject: %+v", got)
						return ErrPolicyUnavailable
					}
					if calls.Add(1) == 1 {
						close(startup)
						select {
						case <-endStartup:
						case <-t.Context().Done():
						}
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					return decide(ctx, action, resource)
				},
				KeepSystemAwake: func(why string) (func(), error) {
					release, err := platform.keep(why)
					return func() {
						if phase != "stopped" {
							close(releasing)
							select {
							case <-endRelease:
							case <-t.Context().Done():
							}
						}
						release()
					}, err
				},
			})
			id := acquireSavedWake(t, book, who)
			deadline := book.Leases()[0].RenewBy
			host, stop := serveRestoredWake(t, book, nil)
			receiveRestoredWake(t, startup)
			settler := watch.NewCheckedRecheck(t.Context(), 30*time.Second, book.RecheckChecked)
			unhook := policy.OnChangeChecked(settler.RequestAndWait)
			t.Cleanup(func() { unhook(); settler.Stop() })
			if phase != "active" {
				if err := host.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "stopped" {
				close(endStartup)
				stop()
				if leases := book.Leases(); len(leases) != 1 || leases[0].ID != id {
					t.Fatalf("stop changed the lease before revoke: %+v", leases)
				}
				if renewed := book.Renew(who, id); !renewed.Applied || renewed.Lease == nil || renewed.Lease.RenewBy != deadline {
					t.Fatalf("permit after Serve returned changed the lease: %+v", renewed)
				}
			}
			edit := make(chan error, 1)
			go func() { edit <- policy.Revoke(subject, ActionHold, ResourceAwake) }()
			if phase != "stopped" {
				receiveRestoredWake(t, releasing)
				select {
				case err := <-edit:
					t.Fatalf("Rights returned before wake release: %v", err)
				default:
				}
				close(endRelease)
			}
			if err := receiveRestoredWake(t, edit); err != nil {
				t.Fatal(err)
			}
			if rows := book.Leases(); len(rows) != 0 {
				t.Fatalf("successful revoke left leases: %+v", rows)
			}
			if took, released := platform.counts(); took != 1 || released != 1 {
				t.Fatalf("successful revoke: took %d, released %d", took, released)
			}
			if phase != "stopped" {
				close(endStartup)
				stop()
			}
		})
	}
}
