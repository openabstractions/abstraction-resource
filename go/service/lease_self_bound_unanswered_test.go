package service

import (
	"context"
	"os"
	"testing"
	"time"

	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

// selfBoundYieldWait is the asker's YieldWait in milliseconds.
const selfBoundYieldWait = 300

// silentHolderCase is one asker's yield request to a holder's lease.
type silentHolderCase struct {
	name      string
	selfBound bool
	lifetime  time.Duration // zero is DefaultLifetime
	observes  bool          // the holder's Observe returns the request, unanswered
	kept      bool
}

// A yield request left unanswered ends a lease bound to its holder's own
// process only as a missed renewal ends a clock lease: the holder never read
// it, for at least one lease lifetime. Another app's short YieldWait, or a
// holder that read the request and has not answered yet, ends nothing; a
// clock lease left unanswered keeps the rules it has today.
func TestUnansweredYieldEndsASelfBoundLease(t *testing.T) {
	self, err := instrument.InspectProcess(os.Getpid())
	if err != nil {
		t.Skipf("no process inspector here: %v", err)
	}
	short := selfBoundYieldWait * time.Millisecond / 2
	for _, c := range []silentHolderCase{
		{name: "silent for a lifetime", selfBound: true, lifetime: short, kept: false},
		{name: "asker's wait shorter than a lifetime", selfBound: true, kept: true},
		{name: "read but not yet answered", selfBound: true, lifetime: short, observes: true, kept: true},
		{name: "clock lease", selfBound: false, kept: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := card(120 * gib)
			book := cardBook(t, in, BookOptions{Lifetime: c.lifetime})
			who := Subject{Program: `C:\holders\silent.exe`, Account: "S-1-5-21-7-1001"}
			got := book.Acquire(context.Background(), who, boundPeer(), instrument.Card0, 100*gib, 0)
			if got.Outcome != wire.AcquireOutcomeAcquired || got.Lease == nil {
				t.Fatalf("the holder could not acquire: %+v", got)
			}
			lease := got.Lease.ID
			if c.selfBound {
				if r := book.bindHolder(who, self, lease, func() error { return nil }); r.Outcome != wire.ProcessBindOutcomeBound {
					t.Fatalf("self-bind %+v", r)
				}
			}
			read := make(chan int, 1)
			if c.observes {
				go func() {
					page, err := book.Observe(context.Background(), who, "", selfBoundYieldWait*4)
					if err != nil {
						t.Errorf("observe: %v", err)
					}
					read <- len(page.Requests)
				}()
			}
			result := book.Acquire(context.Background(), asker(), boundPeer(), instrument.Card0, 60*gib, selfBoundYieldWait)
			if len(result.Asked) != 1 || result.Asked[0].Answer != AnswerUnanswered {
				t.Fatalf("asked %+v", result.Asked)
			}
			if c.observes {
				if n := <-read; n != 1 {
					t.Fatalf("the holder's Observe read %d requests, want 1", n)
				}
			}
			kept := false
			for _, live := range book.Leases() {
				kept = kept || live.ID == lease
			}
			if kept != c.kept {
				t.Fatalf("the silent holder's lease kept %v, want %v", kept, c.kept)
			}
		})
	}
}
