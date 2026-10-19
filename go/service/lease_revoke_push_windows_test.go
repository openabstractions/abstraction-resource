//go:build windows

package service

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	kit "github.com/openabstractions/abstraction-resource/go/holder"
	"github.com/openabstractions/abstraction-resource/go/instrument"
	watch "github.com/openabstractions/abstraction-watch/go"
)

// engineOwned is a started engine process as the holder sees it: it
// signals its own exit through watch.Exits (WATCH-E1).
type engineOwned struct {
	pid    int
	exited <-chan struct{}
}

func (o *engineOwned) PID() int                    { return o.pid }
func (o *engineOwned) Ready(context.Context) error { return nil }
func (o *engineOwned) Exited() <-chan struct{}     { return o.exited }
func (o *engineOwned) Alive() bool {
	select {
	case <-o.exited:
		return false
	default:
		return true
	}
}
func (o *engineOwned) Stop() bool {
	if p, err := os.FindProcess(o.pid); err == nil {
		//unchecked: the process may already have exited; the exit wait decides
		p.Kill()
	}
	<-o.exited
	return true
}

// A revoked lease bound to a process reaches its holder as an event (RES-L7):
// through the real resource host, client and provider-kit holder, with
// renewals and sweeps an hour apart, Recheck ends the lease, the holder's
// yield observation receives the notice, and the holder stops the engine and
// gives the component up with no request and no timer.
func TestRevokedBoundLeaseUnloadsItsHolderAtOnce(t *testing.T) {
	launcher, interpreter := pythonEngine(t, false)
	var revoked atomic.Bool
	standing := func(context.Context, Subject, string, string) error {
		if revoked.Load() {
			return errors.New("the hold rule was revoked")
		}
		return nil
	}
	in := card(100 * gib)
	table := NewTable(pdhFake{in}, nil, time.Nanosecond)
	book, err := OpenBook(BookOptions{Table: table, Hold: permitGate, Yield: permitYield, Standing: standing,
		Settle: time.Second, Lifetime: time.Minute,
		ChildUsage: func(int, string) (int64, error) { return 0, errors.New("no adapter opened") }})
	if err != nil {
		t.Fatal(err)
	}
	leases := servedWithLeases(t, table, book)
	h, err := kit.New(kit.Options{Leases: leases, Resource: instrument.Card0, Idle: time.Hour, Renew: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() { h.Run(ctx); close(ran) }()
	defer func() { cancel(); <-ran; h.Close() }()
	var started *engineOwned
	err = h.Ensure(ctx, "chat", func() (kit.Component, error) {
		return kit.Component{Amount: 24 * gib, Start: func(context.Context) (kit.Owned, error) {
			pid, _ := startEngine(t, launcher, interpreter)
			info, err := instrument.InspectProcess(pid)
			if err != nil {
				return nil, err
			}
			held, err := instrument.HoldProcess(pid, info.StartID)
			if err != nil {
				return nil, err
			}
			defer held.Close()
			source, err := watch.Exits(context.Background(), held)
			if err != nil {
				return nil, err
			}
			t.Cleanup(func() { source.Close() })
			started = &engineOwned{pid: pid, exited: source.Exited()}
			return started, nil
		}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	held := book.Leases()
	if len(held) != 1 {
		t.Fatalf("leases %+v", held)
	}
	if renewBy, err := time.Parse(time.RFC3339Nano, held[0].RenewBy); err != nil || time.Until(renewBy) < kit.LastingAfter {
		t.Fatalf("the engine's lease is on the clock: %+v", held[0])
	}
	revoked.Store(true)
	if err := book.RecheckChecked(ctx); err != nil {
		t.Fatal(err)
	}
	if left := book.Leases(); len(left) != 0 {
		t.Fatalf("Recheck kept %+v", left)
	}
	select {
	case <-started.exited:
	case <-time.After(time.Until(processExitWait(t))):
		t.Fatal("the holder did not stop the engine of the revoked lease")
	}
	// The holder's answer removes the notice: nothing stays in the book.
	notices := func() int {
		book.mu.Lock()
		defer book.mu.Unlock()
		return len(book.waiting)
	}
	for deadline := processExitWait(t); len(h.Residents()) != 0 || notices() != 0; time.Sleep(exitPoll) {
		if time.Now().After(deadline) {
			t.Fatalf("resident %v, notices %d", h.Residents(), notices())
		}
	}
}
