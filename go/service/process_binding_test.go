package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

const bindAccount = "S-1-5-21-7-1001"

func boundBook(t *testing.T, capacity, grant int64) (*Book, *fake, Subject, identity.Process, map[int]instrument.ProcessInfo, string) {
	t.Helper()
	started := time.Now().Add(-time.Minute)
	parent := identity.Process{PID: 700, StartTime: started}
	who := Subject{Program: `C:\oa\modelhost.exe`, Account: bindAccount}
	processes := map[int]instrument.ProcessInfo{
		700: {PID: 700, StartID: "parent-A", BootID: "test-boot", StartTicks: 100, Started: started, Account: bindAccount},
		701: {PID: 701, ParentPID: 700, StartID: "child-A", BootID: "test-boot", StartTicks: 101, Started: started.Add(time.Second), Account: bindAccount},
	}
	in := card(capacity)
	book := cardBook(t, in, BookOptions{InspectProcess: func(pid int) (instrument.ProcessInfo, error) {
		info, ok := processes[pid]
		if !ok {
			return instrument.ProcessInfo{}, errors.New("process cannot be inspected")
		}
		return info, nil
	}})
	result := book.Acquire(context.Background(), who, boundPeer(), instrument.Card0, grant, 0)
	if result.Outcome != wire.AcquireOutcomeAcquired || result.Lease == nil {
		t.Fatalf("initial reservation: %+v", result)
	}
	return book, in, who, parent, processes, result.Lease.ID
}

func bindForTest(book *Book, who Subject, parent identity.Process, lease string, pid int64) wire.ProcessBindResult {
	return book.bindProcess(context.Background(), who, parent, lease, pid, func() error { return nil })
}

func measuredFree(t *testing.T, book *Book) int64 {
	t.Helper()
	got, err := book.Free(instrument.Card0, true)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestBoundChildOffsetsItsOwnReservationOnce(t *testing.T) {
	book, in, who, parent, _, lease := boundBook(t, 100*gib, 60*gib)
	if got := bindForTest(book, who, parent, lease, 701).Outcome; got != wire.ProcessBindOutcomeBound {
		t.Fatalf("bind outcome %s", got)
	}
	in.mu.Lock()
	in.samples = []instrument.Sample{{PID: 701, StartID: "child-A", Program: `C:\engine\llama-server.exe`, Account: bindAccount, Amount: 50 * gib}}
	in.mu.Unlock()
	if got := measuredFree(t, book); got != 40*gib {
		t.Fatalf("free = %d GiB, want 40: child measurement offsets reservation", got/gib)
	}
	if got := book.Acquire(context.Background(), asker(), boundPeer(), instrument.Card0, 40*gib, 0).Outcome; got != wire.AcquireOutcomeAcquired {
		t.Fatalf("remaining 40 GiB could not be granted: %s", got)
	}
}

func TestFreeChecksCreditOutsideBookAndBoundsRemeasurement(t *testing.T) {
	for _, test := range []struct {
		name       string
		reads      int
		removeBoth bool
		want       int64
	}{
		{name: "renewal keeps the basis", reads: 1, want: 20 * gib},
		{name: "release remeasures once", reads: 2, want: 60 * gib},
		{name: "two displacements remove credit", reads: 2, removeBoth: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				book, in, who, parent, processes, lease := boundBook(t, 100*gib, 40*gib)
				child := processes[701]
				child.PID, child.StartID, child.StartTicks = 702, "child-B", 102
				processes[702] = child
				second := book.Acquire(context.Background(), who, boundPeer(), instrument.Card0, 40*gib, 0)
				if second.Outcome != wire.AcquireOutcomeAcquired || second.Lease == nil {
					t.Fatalf("reserve second lease: %+v", second)
				}
				if got := bindForTest(book, who, parent, lease, 701).Outcome; got != wire.ProcessBindOutcomeBound {
					t.Fatalf("bind first lease: %s", got)
				}
				if got := bindForTest(book, who, parent, second.Lease.ID, 702).Outcome; got != wire.ProcessBindOutcomeBound {
					t.Fatalf("bind second lease: %s", got)
				}
				entered := make(chan struct{})
				proceed := make(chan struct{})
				initialReads := in.reads
				lastRead := initialReads
				inspect := book.inspect
				book.inspect = func(pid int) (instrument.ProcessInfo, error) {
					in.mu.Lock()
					read := in.reads
					in.mu.Unlock()
					if read > lastRead {
						lastRead = read
						entered <- struct{}{}
						<-proceed
					}
					return inspect(pid)
				}
				type result struct {
					free int64
					err  error
				}
				done := make(chan result, 1)
				go func() {
					free, err := book.Free(instrument.Card0, true)
					done <- result{free, err}
				}()
				<-entered
				if test.reads == 1 {
					time.Sleep(DefaultLifetime / 10)
					if !book.Renew(who, lease).Applied {
						t.Error("renewal did not apply while measuring")
					}
				} else {
					if !book.Release(who, lease).Applied {
						t.Error("first release did not apply while measuring")
					}
				}
				proceed <- struct{}{}
				if test.reads == 2 {
					<-entered
					if test.removeBoth && !book.Release(who, second.Lease.ID).Applied {
						t.Error("second release did not apply while measuring")
					}
					proceed <- struct{}{}
				}
				got := <-done
				if got.err != nil || got.free != test.want || in.reads-initialReads != test.reads {
					t.Fatalf("Free=%d, err=%v, reads=%d; want %d with %d reads", got.free, got.err,
						in.reads-initialReads, test.want, test.reads)
				}
			})
		})
	}
}

func TestFreeExpiresAndSavesAfterSuccessfulMeasurement(t *testing.T) {
	measureFailure := errors.New("test instrument failed")
	for _, readErr := range []error{nil, measureFailure} {
		name := "successful measurement"
		if readErr != nil {
			name = "instrument failure"
		}
		t.Run(name, func(t *testing.T) {
			at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
			clock := &settableClock{now: at}
			path := filepath.Join(t.TempDir(), "leases.json")
			in := card(100 * gib)
			book := cardBook(t, in, BookOptions{Now: clock.read, Path: path})
			result := book.Acquire(t.Context(), asker(), boundPeer(), instrument.Card0, 40*gib, 0)
			if result.Outcome != wire.AcquireOutcomeAcquired || result.Lease == nil {
				t.Fatalf("initial lease: %+v", result)
			}
			clock.set(at.Add(DefaultLifetime))
			in.err = readErr
			reads := in.reads
			free, err := book.Free(instrument.Card0, true)
			if err != readErr || in.reads != reads+1 {
				t.Fatalf("Free error=%v reads=%d; want %v and one reading", err, in.reads-reads, readErr)
			}
			book.mu.Lock()
			_, live := book.leases[result.Lease.ID]
			book.mu.Unlock()
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var saved persisted
			if err := json.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			if readErr == nil {
				if free != 100*gib || live || len(saved.Leases) != 0 {
					t.Fatalf("expiry Free=%d, live=%v, saved=%+v", free, live, saved.Leases)
				}
			} else if free != 0 || !live || len(saved.Leases) != 1 || saved.Leases[0].ID != result.Lease.ID {
				t.Fatalf("failed measurement Free=%d, live=%v, saved=%+v", free, live, saved.Leases)
			}
		})
	}
}

func TestFreeWithoutPoolKeepsAnotherBooksClaim(t *testing.T) {
	const resource = "test:external-lease"
	external := cardBook(t, card(0), BookOptions{})
	result := external.Acquire(t.Context(), asker(), boundPeer(), resource, gib, 0)
	if result.Outcome != wire.AcquireOutcomeAcquired || result.Lease == nil {
		t.Fatalf("external lease: %+v", result)
	}
	book, err := OpenBook(BookOptions{Table: NewTable(card(0), external.Claims(), DefaultAge), Hold: permitGate})
	if err != nil {
		t.Fatal(err)
	}
	local := book.Acquire(t.Context(), asker(), boundPeer(), "test:local-lease", gib, 0)
	if local.Outcome != wire.AcquireOutcomeAcquired || local.Lease == nil || local.Lease.ID != result.Lease.ID {
		t.Fatalf("fixture needs a local lease with the same ID: %+v; external=%+v", local, result)
	}
	if free, err := book.Free(resource, true); err != nil || free != 0 {
		t.Fatalf("claimed resource: Free=%d, err=%v; want zero", free, err)
	}
	if got := book.AcquireFree(t.Context(), asker(), boundPeer(), resource, gib); got.Outcome != wire.AcquireFreeOutcomeHeld ||
		got.Lease != nil || len(got.Asked) != 0 {
		t.Fatalf("claimed resource: AcquireFree=%+v; want held", got)
	}
	if free, err := book.Free("test:unclaimed", true); err != nil || free <= 0 {
		t.Fatalf("unclaimed resource: Free=%d, err=%v; want available", free, err)
	}
}

func TestMeasuredChildAboveEstimateStaysCharged(t *testing.T) {
	book, in, who, parent, _, lease := boundBook(t, 100*gib, 40*gib)
	if got := bindForTest(book, who, parent, lease, 701).Outcome; got != wire.ProcessBindOutcomeBound {
		t.Fatalf("bind outcome %s", got)
	}
	in.mu.Lock()
	in.samples = []instrument.Sample{{PID: 701, StartID: "child-A", Program: `C:\engine\llama-server.exe`, Account: bindAccount, Amount: 60 * gib}}
	in.mu.Unlock()
	if got := measuredFree(t, book); got != 40*gib {
		t.Fatalf("free = %d GiB, want 40: measured use exceeds estimate", got/gib)
	}
}

func TestBindingRequiresVerifiedDirectChildAndOwner(t *testing.T) {
	book, _, who, parent, processes, lease := boundBook(t, 100*gib, 40*gib)
	child := processes[701]
	child.ParentPID = 12
	processes[701] = child
	if got := bindForTest(book, who, parent, lease, 701).Outcome; got != wire.ProcessBindOutcomeUnverifiable {
		t.Fatalf("nonchild bound: %s", got)
	}
	child.ParentPID, child.Account = 700, "another account"
	processes[701] = child
	if got := bindForTest(book, who, parent, lease, 701).Outcome; got != wire.ProcessBindOutcomeUnverifiable {
		t.Fatalf("cross-account child bound: %s", got)
	}
	child.Account = bindAccount
	processes[701] = child
	child.StartTicks = 99
	child.Started = parent.StartTime.Add(-time.Second)
	processes[701] = child
	if got := bindForTest(book, who, parent, lease, 701).Outcome; got != wire.ProcessBindOutcomeUnverifiable {
		t.Fatalf("child created before parent bound: %s", got)
	}
	child.StartTicks = 101
	child.Started = parent.StartTime.Add(time.Second)
	processes[701] = child
	if got := book.bindProcess(t.Context(), who, parent, lease, 701, func() error { return errors.New("caller pin invalid") }).Outcome; got != wire.ProcessBindOutcomeUnverifiable {
		t.Fatalf("unbound parent accepted: %s", got)
	}
	rechecks := 0
	if got := book.bindProcess(t.Context(), who, parent, lease, 701, func() error {
		rechecks++
		if rechecks == 2 {
			return errors.New("caller exited during inspection")
		}
		return nil
	}).Outcome; got != wire.ProcessBindOutcomeUnverifiable {
		t.Fatalf("parent that exited during inspection bound: %s", got)
	}
	other := Subject{Program: `C:\other\provider.exe`, Account: bindAccount}
	if got := bindForTest(book, other, parent, lease, 701).Outcome; got != wire.ProcessBindOutcomeRefused {
		t.Fatalf("another program bound lease: %s", got)
	}
	delete(processes, 701)
	if got := bindForTest(book, who, parent, lease, 701).Outcome; got != wire.ProcessBindOutcomeUnverifiable {
		t.Fatalf("uninspectable child bound: %s", got)
	}
}

func TestStaleSampleOrReusedChildPIDGetsNoCredit(t *testing.T) {
	book, in, who, parent, processes, lease := boundBook(t, 100*gib, 40*gib)
	if got := bindForTest(book, who, parent, lease, 701).Outcome; got != wire.ProcessBindOutcomeBound {
		t.Fatalf("bind outcome %s", got)
	}
	in.mu.Lock()
	in.samples = []instrument.Sample{{PID: 701, StartID: "old-sample", Program: `C:\engine\llama-server.exe`, Account: bindAccount, Amount: 35 * gib}}
	in.mu.Unlock()
	if got := measuredFree(t, book); got != 25*gib {
		t.Fatalf("stale sample credited: free %d GiB", got/gib)
	}
	child := processes[701]
	child.StartID = "child-B"
	processes[701] = child
	in.mu.Lock()
	in.samples[0].StartID = "child-A"
	in.mu.Unlock()
	if got := measuredFree(t, book); got != 25*gib {
		t.Fatalf("reused PID credited: free %d GiB", got/gib)
	}
}

func TestOneChildCannotBindTwoLeases(t *testing.T) {
	book, _, who, parent, _, first := boundBook(t, 100*gib, 30*gib)
	second := book.Acquire(context.Background(), who, boundPeer(), instrument.Card0, 30*gib, 0)
	if second.Lease == nil {
		t.Fatalf("second lease: %+v", second)
	}
	if got := bindForTest(book, who, parent, first, 701).Outcome; got != wire.ProcessBindOutcomeBound {
		t.Fatalf("first bind %s", got)
	}
	if got := bindForTest(book, who, parent, second.Lease.ID, 701).Outcome; got != wire.ProcessBindOutcomeRefused {
		t.Fatalf("second bind %s", got)
	}
}

// A measured engine below the directly bound host spends the same reservation.
// The fake inspector supplies the kernel generation/parent observations; no
// process, GPU counter or platform power request is started.
func TestBoundDescendantOffsetsReservationWithVerifiedAncestry(t *testing.T) {
	book, in, who, parent, processes, lease := boundBook(t, 100*gib, 60*gib)
	if got := bindForTest(book, who, parent, lease, 701).Outcome; got != wire.ProcessBindOutcomeBound {
		t.Fatal(got)
	}
	processes[702] = instrument.ProcessInfo{PID: 702, ParentPID: 701, StartID: "grandchild-A", BootID: "test-boot", StartTicks: 102, Account: bindAccount}
	in.samples = []instrument.Sample{{PID: 702, StartID: "grandchild-A", Program: `C:\engine\worker.exe`, Account: bindAccount, Amount: 50 * gib}}
	if got := measuredFree(t, book); got != 40*gib {
		t.Fatalf("free = %d GiB, want 40: descendant measured use must offset the reservation once", got/gib)
	}
}

func TestDescendantCreditRefusesUnprovenEdges(t *testing.T) {
	for _, fault := range []string{"unrelated", "account", "boot", "equal-tick", "older-child", "reused-leaf", "missing-parent", "empty-generation", "cycle", "recheck", "depth"} {
		t.Run(fault, func(t *testing.T) {
			book, in, who, parent, processes, lease := boundBook(t, 100*gib, 60*gib)
			if got := bindForTest(book, who, parent, lease, 701).Outcome; got != wire.ProcessBindOutcomeBound {
				t.Fatal(got)
			}
			processes[702] = instrument.ProcessInfo{PID: 702, ParentPID: 701, StartID: "middle", BootID: "test-boot", StartTicks: 102, Account: bindAccount}
			leaf := instrument.ProcessInfo{PID: 703, ParentPID: 702, StartID: "leaf", BootID: "test-boot", StartTicks: 103, Account: bindAccount}
			processes[703] = leaf
			in.samples = []instrument.Sample{{PID: 703, StartID: "leaf", Program: `C:\engine\worker.exe`, Account: bindAccount, Amount: 50 * gib}}
			middle := processes[702]
			switch fault {
			case "unrelated":
				middle.ParentPID = 0
			case "account":
				middle.Account = "other"
			case "boot":
				middle.BootID = "other"
			case "equal-tick":
				middle.StartTicks = leaf.StartTicks
			case "older-child":
				middle.StartTicks = leaf.StartTicks + 1
			case "reused-leaf":
				leaf.StartID = "new-leaf"
				processes[703] = leaf
			case "missing-parent":
				middle.ParentPID = 999
			case "empty-generation":
				middle.StartID = ""
			case "cycle":
				middle.ParentPID = 703
			case "recheck":
				calls := 0
				original := book.inspect
				book.inspect = func(pid int) (instrument.ProcessInfo, error) {
					p, err := original(pid)
					if pid == 702 {
						calls++
						if calls > 1 {
							p.ParentPID = 999
						}
					}
					return p, err
				}
			case "depth":
				for pid := 703; pid <= 831; pid++ {
					processes[pid] = instrument.ProcessInfo{PID: pid, ParentPID: pid - 1, StartID: "deep-" + string(rune(pid)), BootID: "test-boot", StartTicks: uint64(pid), Account: bindAccount}
				}
				in.samples[0].PID, in.samples[0].StartID = 831, processes[831].StartID
			}
			processes[702] = middle
			if got := measuredFree(t, book); got != 0 {
				t.Fatalf("unproven %s credited: free %d GiB, want 0", fault, got/gib)
			}
		})
	}
}

func TestDescendantOverlappingBindingsCreditOneSubjectOnce(t *testing.T) {
	for _, mode := range []string{"same-subject", "conflicting-subject", "exact-direct"} {
		t.Run(mode, func(t *testing.T) {
			book, in, who, parent, processes, first := boundBook(t, 100*gib, 40*gib)
			if got := bindForTest(book, who, parent, first, 701).Outcome; got != wire.ProcessBindOutcomeBound {
				t.Fatal(got)
			}
			other := who
			if mode != "same-subject" {
				other.Program = `C:\other\host.exe`
			}
			second := book.Acquire(context.Background(), other, boundPeer(), instrument.Card0, 20*gib, 0)
			if second.Lease == nil {
				t.Fatal(second)
			}
			processes[702] = instrument.ProcessInfo{PID: 702, ParentPID: 701, StartID: "middle", BootID: "test-boot", StartTicks: 102, Started: processes[701].Started.Add(time.Second), Account: bindAccount}
			if got := bindForTest(book, other, identity.Process{PID: 701, StartTime: processes[701].Started}, second.Lease.ID, 702).Outcome; got != wire.ProcessBindOutcomeBound {
				t.Fatal(got)
			}
			processes[703] = instrument.ProcessInfo{PID: 703, ParentPID: 702, StartID: "leaf", BootID: "test-boot", StartTicks: 103, Account: bindAccount}
			in.samples = []instrument.Sample{{PID: 703, StartID: "leaf", Program: `C:\engine\worker.exe`, Account: bindAccount, Amount: 50 * gib}}
			want := int64(40 * gib)
			if mode == "conflicting-subject" {
				want = 0
			} else if mode == "exact-direct" {
				in.samples[0].PID, in.samples[0].StartID = 702, "middle"
				want = 10 * gib
			}
			if got := measuredFree(t, book); got != want {
				t.Fatalf("%s: free %d GiB, want %d", mode, got/gib, want/gib)
			}
		})
	}
}
