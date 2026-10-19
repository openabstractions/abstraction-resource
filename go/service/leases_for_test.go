package service

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	rights "github.com/openabstractions/abstraction-rights/go/abstraction/rights/api"
)

func TestAcquireForKeepsAppsSeparateThroughRevocationAndFinalRelease(t *testing.T) {
	me, err := identity.Self()
	if err != nil {
		t.Fatal(err)
	}
	account, err := me.Account()
	if err != nil {
		t.Fatal(err)
	}
	a := rights.Subject{Account: account, Program: filepath.Join(t.TempDir(), "app-a.exe")}
	b := rights.Subject{Account: account, Program: filepath.Join(t.TempDir(), "app-b.exe")}
	permit := map[string]bool{a.Program: true, b.Program: true}
	var policyMu sync.RWMutex
	system, display := &platformWake{}, &platformWake{}
	book := cardBook(t, card(120*gib), BookOptions{KeepSystemAwake: system.keep, KeepAwake: display.keep,
		Standing: func(_ context.Context, s Subject, action, resource string) error {
			policyMu.RLock()
			defer policyMu.RUnlock()
			if action != ActionHold || resource != ResourceAwake || s.Account != account || !permit[s.Program] {
				return errors.New("not granted")
			}
			return nil
		}})
	var designated atomic.Bool
	designated.Store(true)
	c := serve(t, book.table, permitGate, book, func(context.Context, *identity.Peer, string, string) bool { return designated.Load() })
	acquire := func(s rights.Subject) wire.AcquireResult {
		r, e := c.AcquireForContext(context.Background(), s, ResourceAwake, 0, 0)
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	first, second := acquire(a), acquire(b)
	if first.Outcome != wire.AcquireOutcomeAcquired || second.Outcome != wire.AcquireOutcomeAcquired || first.Lease.ID == second.Lease.ID {
		t.Fatal(first, second)
	}
	rows := book.AwakeHolds()
	if len(rows) != 2 || rows[0].Program != a.Program || rows[1].Program != b.Program {
		t.Fatal(rows)
	}
	if changed, e := c.Renew(first.Lease.ID); e != nil || !changed.Applied {
		t.Fatal(changed, e)
	}
	policyMu.Lock()
	permit[a.Program] = false
	policyMu.Unlock()
	book.Recheck(context.Background())
	if rows = book.AwakeHolds(); len(rows) != 1 || rows[0].Program != b.Program {
		t.Fatal(rows)
	}
	if _, released := system.counts(); released != 0 {
		t.Fatal("A revoke ended B system wake")
	}
	designated.Store(false)
	if changed, e := c.Release(second.Lease.ID); e != nil || changed.Applied {
		t.Fatal("undesignated runner maintained another subject", changed, e)
	}
	designated.Store(true)
	if changed, e := c.Release(second.Lease.ID); e != nil || !changed.Applied {
		t.Fatal(changed, e)
	}
	awaitFixtureWake(t, book)
	if taken, released := system.counts(); taken != 1 || released != 1 {
		t.Fatal(taken, released)
	}
	if taken, _ := display.counts(); taken != 0 {
		t.Fatal("download woke display")
	}
}

func TestAcquireForRefusesOrdinaryCallerCrossAccountAndUngrantableSubject(t *testing.T) {
	me, err := identity.Self()
	if err != nil {
		t.Fatal(err)
	}
	account, err := me.Account()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		account      string
		designated   bool
		denyStanding bool
		wantChecks   int32
	}{
		{name: "ordinary caller", account: account},
		{name: "cross account", account: "another-account", designated: true},
		{name: "ungranted subject", account: account, designated: true, denyStanding: true, wantChecks: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Each Host owns its Book until Serve has joined.
			var checks atomic.Int32
			book := cardBook(t, card(120*gib), BookOptions{Standing: func(context.Context, Subject, string, string) error {
				checks.Add(1)
				if tc.denyStanding {
					return errors.New("not granted")
				}
				return nil
			}})
			var enforcer func(context.Context, *identity.Peer, string, string) bool
			if tc.designated {
				enforcer = func(context.Context, *identity.Peer, string, string) bool { return true }
			}
			c := serve(t, book.table, permitGate, book, enforcer)
			subject := rights.Subject{Account: tc.account, Program: filepath.Join(t.TempDir(), "app.exe")}
			r, err := c.AcquireForContext(context.Background(), subject, ResourceAwake, 0, 0)
			if err != nil || r.Outcome != wire.AcquireOutcomeNotPermitted || r.Lease != nil || len(r.Asked) != 0 {
				t.Fatalf("expected a typed refusal with no lease or yield, got %+v and %v", r, err)
			}
			if got := checks.Load(); got != tc.wantChecks {
				t.Fatalf("standing decisions = %d, want %d", got, tc.wantChecks)
			}
			if len(book.Leases()) != 0 {
				t.Fatal("an assertion granted a lease")
			}
		})
	}
}
