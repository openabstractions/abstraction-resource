package service

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	resourceclient "github.com/openabstractions/abstraction-resource/go/client"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

// parkedDeadline is the caller's own deadline in the parked observation
// test. A timed Observe ends there with an error; a parked one answers the
// unchanged page. Any length well under the 30 s wire maximum shows it.
const parkedDeadline = 200 * time.Millisecond

// A holder's Observe of the wire maximum parks on the lease service through
// the real host and client (IPC-A5, WATCH-W5): at the caller's own deadline
// it reads the unchanged page with no error, and a notice wakes it.
func TestHolderObservationParksOnTheLeaseService(t *testing.T) {
	var revoked atomic.Bool
	standing := func(context.Context, Subject, string, string) error {
		if revoked.Load() {
			return errors.New("the hold rule was revoked")
		}
		return nil
	}
	table := NewTable(pdhFake{card(100 * gib)}, nil, time.Nanosecond)
	book, err := OpenBook(BookOptions{Table: table, Hold: permitGate, Yield: permitYield, Standing: standing,
		Settle: time.Second, Lifetime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	_, endpoint := serveEndpointFixture(t, table, permitGate, book)
	self, err := identity.Self()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// A kept session needs the server's identity, as the runtime's typed
	// resolvers give it.
	leases := resourceclient.NewWithTransport(listen.FrameClient{Endpoint: endpoint,
		Server: &listen.ServerExpectation{Principal: self, Program: program}})
	acquired, err := leases.Acquire(instrument.Card0, gib, 0)
	if err != nil || acquired.Lease == nil {
		t.Fatalf("acquire: %+v %v", acquired, err)
	}
	start, err := leases.Observe(t.Context(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(t.Context(), parkedDeadline)
	defer cancel()
	page, err := leases.Observe(short, start.Next, resourceclient.ObserveWait)
	if err != nil || len(page.Requests) != 0 || page.Next != start.Next {
		t.Fatalf("a parked observation at its caller's deadline: %+v %v", page, err)
	}
	woken := make(chan wire.YieldPage, 1)
	go func() {
		page, err := leases.Observe(t.Context(), start.Next, resourceclient.ObserveWait)
		if err != nil {
			t.Error(err)
		}
		woken <- page
	}()
	book.mu.Lock()
	book.leases[acquired.Lease.ID].watched = true
	book.mu.Unlock()
	revoked.Store(true)
	if err := book.RecheckChecked(t.Context()); err != nil {
		t.Fatal(err)
	}
	page = <-woken
	if len(page.Requests) != 1 || page.Requests[0].Lease != acquired.Lease.ID || page.Requests[0].Reason != RevokedReason {
		t.Fatalf("the notice did not wake the parked observation: %+v", page)
	}
}
