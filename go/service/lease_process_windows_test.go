//go:build windows

package service

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

// exitPoll is how often the test looks for the ended lease; the book ends
// it on the exit itself, so the wait is the test deadline's
// (processExitWait).
const exitPoll = 10 * time.Millisecond

// processExitWait is how long the test waits for the exit to end the lease:
// until a twentieth before the test's own deadline.
func processExitWait(t *testing.T) time.Time {
	t.Helper()
	if end, ok := t.Deadline(); ok {
		return time.Now().Add(time.Until(end) * 19 / 20)
	}
	return time.Now().Add(unboundedExitWait)
}

// unboundedExitWait bounds the wait under go test -timeout=0, which sets no
// deadline: an exit is seen in milliseconds, an hour is any machine's margin.
const unboundedExitWait = time.Hour

// A lease bound to a process lives exactly as long as that process (RES-L4):
// through the real resource host and client, the engine's launcher is bound,
// its renew_by is written once, far out, a renewal writes nothing to the
// book file and arms no expiry, and the lease ends, in memory and on disk,
// when the launcher exits, with nobody renewing it.
func TestBoundLeaseLivesExactlyAsLongAsItsProcess(t *testing.T) {
	launcher, interpreter := pythonEngine(t, false)
	in := card(100 * gib)
	table := NewTable(pdhFake{in}, nil, time.Nanosecond)
	path := filepath.Join(t.TempDir(), "leases.json")
	book, err := OpenBook(BookOptions{Table: table, Path: path, Hold: permitGate, Yield: permitYield,
		Standing: permitStanding, Settle: time.Second, Lifetime: time.Minute,
		ChildUsage: func(int, string) (int64, error) { return 0, errors.New("no adapter opened") }})
	if err != nil {
		t.Fatal(err)
	}
	leases := servedWithLeases(t, table, book)
	acquired, err := leases.Acquire(instrument.Card0, 24*gib, 0)
	if err != nil || acquired.Outcome != wire.AcquireOutcomeAcquired || acquired.Lease == nil {
		t.Fatalf("acquire: %+v %v", acquired, err)
	}
	id := acquired.Lease.ID
	launcherPID, _ := startEngine(t, launcher, interpreter)
	if bound, err := leases.BindProcess(id, launcherPID); err != nil || bound.Outcome != wire.ProcessBindOutcomeBound {
		t.Fatalf("bind: %+v %v", bound, err)
	}
	renewed, err := leases.Renew(id)
	if err != nil || !renewed.Applied || renewed.Lease == nil {
		t.Fatalf("renew: %+v %v", renewed, err)
	}
	renewBy, err := time.Parse(time.RFC3339Nano, renewed.Lease.RenewBy)
	if err != nil || time.Until(renewBy) < 24*time.Hour {
		t.Fatalf("a bound lease's renew_by %q is on the clock", renewed.Lease.RenewBy)
	}
	written, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(written, []byte(`"process_pid"`)) {
		t.Fatalf("book after the bind: %s %v", written, err)
	}
	if again, err := leases.Renew(id); err != nil || !again.Applied || again.Lease.RenewBy != renewed.Lease.RenewBy {
		t.Fatalf("second renew: %+v %v", again, err)
	}
	if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, written) {
		t.Fatalf("a renewal rewrote the book:\n%s\nwas\n%s", now, written)
	}
	if due, ok := book.nextDue(); ok {
		t.Fatalf("a bound lease arms an expiry at %v", due)
	}
	process, err := os.FindProcess(launcherPID)
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	for deadline := processExitWait(t); ; time.Sleep(exitPoll) {
		// The counted writer saves the ended lease after the book drops it.
		now, err := os.ReadFile(path)
		if len(book.Leases()) == 0 && err == nil && !bytes.Contains(now, []byte(id)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the lease outlived its process: %+v; book file: %s %v", book.Leases(), now, err)
		}
	}
	if changed, err := leases.Renew(id); err != nil || changed.Applied {
		t.Fatalf("renewing the ended lease: %+v %v", changed, err)
	}
}

// A restored bound lease is watched again: one whose process still runs
// keeps living with it, and one whose process has exited ends at open.
func TestRestoredBoundLeaseFollowsItsProcess(t *testing.T) {
	self, err := instrument.InspectProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	path := filepath.Join(t.TempDir(), "leases.json")
	book, err := OpenBook(BookOptions{Table: NewTable(card(100*gib), nil, time.Nanosecond), Path: path})
	if err != nil {
		t.Fatal(err)
	}
	book.mu.Lock()
	book.leases["lease-1"] = &record{ID: "lease-1", Resource: instrument.Card0, Amount: gib, Program: "p", Account: bindAccount,
		Since: now, RenewBy: now.Add(time.Minute), ProcessPID: self.PID, ProcessStart: self.StartID}
	book.leases["lease-2"] = &record{ID: "lease-2", Resource: instrument.Card0, Amount: gib, Program: "p", Account: bindAccount,
		Since: now, RenewBy: now.Add(time.Minute), ProcessPID: self.PID, ProcessStart: "1"}
	before := book.currentRevision()
	book.save()
	book.unlockAfterSave(t.Context(), before, true)
	reopened, err := OpenBook(BookOptions{Table: NewTable(card(100*gib), nil, time.Nanosecond), Path: path})
	if err != nil {
		t.Fatal(err)
	}
	got := reopened.Leases()
	if len(got) != 1 || got[0].ID != "lease-1" {
		t.Fatalf("restored %+v", got)
	}
	if renewBy, err := time.Parse(time.RFC3339Nano, got[0].RenewBy); err != nil || time.Until(renewBy) < 24*time.Hour {
		t.Fatalf("the restored bound lease is on the clock: %q", got[0].RenewBy)
	}
	// Ending the lease stops its watch of this process.
	if released := reopened.Release(Subject{Program: "p", Account: bindAccount}, "lease-1"); !released.Applied {
		t.Fatal("the restored lease did not release")
	}
	reopened.mu.Lock()
	defer reopened.mu.Unlock()
	if len(reopened.watches) != 0 {
		t.Fatalf("watches left after the release: %d", len(reopened.watches))
	}
}
