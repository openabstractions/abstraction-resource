package service

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

// lendGate permits every hold and decides LendAction by its switch: 0
// permits, 1 refuses, 2 cannot answer.
type lendGate struct{ lend atomic.Int32 }

func (g *lendGate) check(_ context.Context, _ *identity.Peer, action, _ string) error {
	if action != LendAction {
		return nil
	}
	switch g.lend.Load() {
	case 1:
		return errors.New("no lend rule")
	case 2:
		return ErrPolicyUnavailable
	}
	return nil
}

// fixtureProgram spells a fixture program's Windows image path as this
// platform's absolute path. A borrower's program is compared as a subject
// program (identity SameSubjectProgram), which admits only an absolute path,
// and a drive-letter path is relative off Windows.
func fixtureProgram(windows string) string {
	if runtime.GOOS == "windows" {
		return windows
	}
	return "/" + strings.ReplaceAll(strings.TrimPrefix(windows, `C:\`), `\`, "/")
}

func modelhost(account string) Subject {
	return Subject{Program: fixtureProgram(`C:\oa\modelhostd.exe`), Account: account}
}

func acquired(t *testing.T, book *Book, who Subject, resource string, amount int64) string {
	t.Helper()
	got := book.Acquire(context.Background(), who, boundPeer(), resource, amount, 0)
	if got.Outcome != wire.AcquireOutcomeAcquired || got.Lease == nil {
		t.Fatalf("%s could not acquire %d bytes of %s: %+v", who.Program, amount, resource, got)
	}
	return got.Lease.ID
}

// RES-L11 over the served endpoint: the caller is this test binary, its
// holding taken through the client. AddBorrower without the lend rule, on
// another account's lease and on another pool reads not_permitted,
// not_permitted and other_pool; a borrower_program other than the lease's
// holder reads not_permitted (amendment A3).
func TestLeaseGroupAdmissionOverTheWire(t *testing.T) {
	gate := &lendGate{}
	in := card(100 * gib)
	table := NewTable(in, nil, time.Nanosecond)
	book, err := OpenBook(BookOptions{Table: table, Hold: gate.check, Yield: permitYield, Standing: permitStanding})
	if err != nil {
		t.Fatal(err)
	}
	client := servedWithLeases(t, table, book)
	ctx := context.Background()
	got, err := client.Acquire(instrument.Card0, 8*gib, 0)
	if err != nil || got.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatalf("holding: %+v %v", got, err)
	}
	holding := got.Lease.ID
	book.mu.Lock()
	account := book.leases[holding].Account
	book.mu.Unlock()
	if account == "" {
		t.Skip("this platform names no account for the caller")
	}
	borrower := acquired(t, book, modelhost(account), instrument.Card0, 4*gib)
	foreign := acquired(t, book, modelhost(account+"-other"), instrument.Card0, gib)
	elsewhere := acquired(t, book, modelhost(account), instrument.Memory, gib)
	engine := modelhost(account).Program

	want := func(name string, result wire.GroupChangeResult, err error, outcome wire.GroupChangeOutcome, borrowers int64) {
		t.Helper()
		if err != nil || result.Outcome != outcome || result.Borrowers != borrowers {
			t.Fatalf("%s: %+v %v; want %s with %d borrowers", name, result, err, outcome, borrowers)
		}
	}
	gate.lend.Store(1)
	result, err := client.AddBorrower(ctx, holding, borrower, engine)
	want("without lend", result, err, wire.GroupChangeOutcomeNotPermitted, 0)
	gate.lend.Store(2)
	result, err = client.AddBorrower(ctx, holding, borrower, engine)
	want("lend undecidable", result, err, wire.GroupChangeOutcomeUnavailable, 0)
	gate.lend.Store(0)
	result, err = client.AddBorrower(ctx, holding, foreign, engine)
	want("another account's lease", result, err, wire.GroupChangeOutcomeNotPermitted, 0)
	result, err = client.AddBorrower(ctx, holding, elsewhere, engine)
	want("another pool", result, err, wire.GroupChangeOutcomeOtherPool, 0)
	result, err = client.AddBorrower(ctx, holding, "lease-999", engine)
	want("no such lease", result, err, wire.GroupChangeOutcomeUnknownLease, 0)
	result, err = client.AddBorrower(ctx, holding, holding, self(t))
	want("the holding itself", result, err, wire.GroupChangeOutcomeInvalid, 0)
	result, err = client.AddBorrower(ctx, borrower, holding, self(t))
	want("a holding the caller does not hold", result, err, wire.GroupChangeOutcomeNotPermitted, 0)
	result, err = client.AddBorrower(ctx, holding, borrower, fixtureProgram(`C:\oa\pytorchd.exe`))
	want("another program's lease", result, err, wire.GroupChangeOutcomeNotPermitted, 0)
	result, err = client.AddBorrower(ctx, holding, borrower, engine)
	want("admitted", result, err, wire.GroupChangeOutcomeApplied, 1)
	result, err = client.AddBorrower(ctx, holding, borrower, engine)
	want("added again", result, err, wire.GroupChangeOutcomeApplied, 1)
	result, err = client.RemoveBorrower(ctx, holding, foreign)
	want("removing a non-member", result, err, wire.GroupChangeOutcomeApplied, 1)
	result, err = client.RemoveBorrower(ctx, holding, borrower)
	want("removed", result, err, wire.GroupChangeOutcomeApplied, 0)
}

// RES-L11: a group holds at most MaxBorrowers; the seventeenth reads full.
func TestLeaseGroupIsFullAtSeventeen(t *testing.T) {
	book := cardBook(t, card(100*gib), BookOptions{Hold: (&lendGate{}).check})
	owner := Subject{Program: `C:\oa\residencyd.exe`, Account: bindAccount}
	holding := acquired(t, book, owner, instrument.Card0, 8*gib)
	for i := 1; i <= MaxBorrowers+1; i++ {
		engine := Subject{Program: fixtureProgram(`C:\oa\engine` + strconv.Itoa(i) + `.exe`), Account: bindAccount}
		lease := acquired(t, book, engine, instrument.Card0, gib)
		result := book.AddBorrower(context.Background(), owner, boundPeer(), holding, lease, programOf(book, lease))
		if i <= MaxBorrowers && (result.Outcome != wire.GroupChangeOutcomeApplied || result.Borrowers != int64(i)) {
			t.Fatalf("borrower %d: %+v", i, result)
		}
		if i == MaxBorrowers+1 && (result.Outcome != wire.GroupChangeOutcomeFull || result.Borrowers != MaxBorrowers) {
			t.Fatalf("borrower %d: %+v; want full with %d", i, result, MaxBorrowers)
		}
	}
}

// RES-L11: a member leaves when its lease ends, by release or expiry, and
// the group ends with its holding. Groups survive a restart with their
// leases.
func TestGroupMemberLeavesWhenItsLeaseEnds(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	path := filepath.Join(t.TempDir(), "leases.json")
	book := cardBook(t, card(100*gib), BookOptions{Hold: (&lendGate{}).check, Now: clock, Path: path, Lifetime: time.Minute})
	owner := Subject{Program: `C:\oa\residencyd.exe`, Account: bindAccount}
	holding := acquired(t, book, owner, instrument.Card0, 8*gib)
	released := acquired(t, book, modelhost(bindAccount), instrument.Card0, gib)
	expiring := acquired(t, book, Subject{Program: fixtureProgram(`C:\oa\pytorchd.exe`), Account: bindAccount}, instrument.Card0, gib)
	for _, lease := range []string{released, expiring} {
		if got := book.AddBorrower(context.Background(), owner, boundPeer(), holding, lease, programOf(book, lease)); got.Outcome != wire.GroupChangeOutcomeApplied {
			t.Fatalf("add %s: %+v", lease, got)
		}
	}
	reopened, err := OpenBook(BookOptions{Table: NewTable(card(100*gib), nil, time.Nanosecond), Hold: (&lendGate{}).check,
		Now: clock, Path: path, Lifetime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.RemoveBorrower(context.Background(), owner, boundPeer(), holding, "lease-none"); got.Borrowers != 2 {
		t.Fatalf("the group did not survive the restart: %+v", got)
	}
	if change := book.Release(modelhost(bindAccount), released); !change.Applied {
		t.Fatal("release")
	}
	if got := book.RemoveBorrower(context.Background(), owner, boundPeer(), holding, "lease-none"); got.Borrowers != 1 {
		t.Fatalf("a released member stayed: %+v", got)
	}
	// The holding is renewed; the other member is not.
	now = now.Add(45 * time.Second)
	if change := book.Renew(owner, holding); !change.Applied {
		t.Fatal("renew holding")
	}
	now = now.Add(30 * time.Second)
	book.Expire()
	if got := book.RemoveBorrower(context.Background(), owner, boundPeer(), holding, "lease-none"); got.Borrowers != 0 || book.hasBorrowers(holding) {
		t.Fatalf("an expired member stayed: %+v", got)
	}
	// The group ends with its holding: its former member joins another.
	member := acquired(t, book, modelhost(bindAccount), instrument.Card0, gib)
	if got := book.AddBorrower(context.Background(), owner, boundPeer(), holding, member, programOf(book, member)); got.Outcome != wire.GroupChangeOutcomeApplied {
		t.Fatalf("add: %+v", got)
	}
	book.Release(owner, holding)
	other := acquired(t, book, owner, instrument.Card0, 8*gib)
	if got := book.AddBorrower(context.Background(), owner, boundPeer(), other, member, programOf(book, member)); got.Outcome != wire.GroupChangeOutcomeApplied || got.Borrowers != 1 {
		t.Fatalf("a member of an ended group: %+v", got)
	}
	if got := book.AddBorrower(context.Background(), owner, boundPeer(), holding, member, programOf(book, member)); got.Outcome != wire.GroupChangeOutcomeNotPermitted {
		t.Fatalf("an ended holding still groups: %+v", got)
	}
}

// RES-L12: under pressure Acquire asks the borrower before its holding, and
// the holding only after the borrower is gone. The plan alone would ask the
// holding, whose grant covers the shortfall by itself.
func TestAcquireAsksTheBorrowerBeforeItsHolding(t *testing.T) {
	in := card(20 * gib)
	book := cardBook(t, in, BookOptions{Hold: (&lendGate{}).check})
	holding := newHolder(t, book, in, "residencyd", 8*gib)
	borrower := newHolder(t, book, in, "modelhostd", 4*gib)
	if got := book.AddBorrower(context.Background(), holding.who, boundPeer(), holding.lease, borrower.lease, programOf(book, borrower.lease)); got.Outcome != wire.GroupChangeOutcomeApplied {
		t.Fatalf("add: %+v", got)
	}
	// When the holding sees its request, is the borrower's lease gone?
	borrowerGone := make(chan bool, 1)
	go func() {
		select {
		case <-holding.seen:
			book.mu.Lock()
			_, live := book.leases[borrower.lease]
			book.mu.Unlock()
			borrowerGone <- !live
		case <-time.After(10 * time.Second):
			close(borrowerGone)
		}
	}()
	result := book.Acquire(context.Background(), asker(), boundPeer(), instrument.Card0, 16*gib, 10000)
	if result.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatalf("acquire: %+v", result)
	}
	if len(result.Asked) != 2 || result.Asked[0].Holder != borrower.who.Program || result.Asked[1].Holder != holding.who.Program {
		t.Fatalf("asked %+v; want the borrower, then the holding", result.Asked)
	}
	gone, asked := <-borrowerGone
	if !asked {
		t.Fatal("the holding was never asked")
	}
	if !gone {
		t.Fatal("the holding was asked while its borrower's lease stood")
	}
}

// RES-L12: a borrower that refuses keeps its holding unasked.
func TestHoldingIsNotAskedWhileItsBorrowerRemains(t *testing.T) {
	in := card(20 * gib)
	book := cardBook(t, in, BookOptions{Hold: (&lendGate{}).check})
	holding := newHolder(t, book, in, "residencyd", 8*gib)
	borrower := newHolder(t, book, in, "modelhostd", 4*gib, func(h *holder) { h.refuse = "serving a chat" })
	if got := book.AddBorrower(context.Background(), holding.who, boundPeer(), holding.lease, borrower.lease, programOf(book, borrower.lease)); got.Outcome != wire.GroupChangeOutcomeApplied {
		t.Fatalf("add: %+v", got)
	}
	result := book.Acquire(context.Background(), asker(), boundPeer(), instrument.Card0, 16*gib, 3000)
	if result.Outcome != wire.AcquireOutcomeHoldersRefused {
		t.Fatalf("acquire: %+v", result)
	}
	if holding.times() != 0 || borrower.times() == 0 {
		t.Fatalf("holding asked %d times, borrower %d; want 0 and at least 1", holding.times(), borrower.times())
	}
}

// RES-L11 and RES-L3: YieldBorrowers puts a yield request to each member,
// naming the caller's program, before it returns.
func TestYieldBorrowersAsksEveryMember(t *testing.T) {
	in := card(100 * gib)
	book := cardBook(t, in, BookOptions{Hold: (&lendGate{}).check})
	owner := Subject{Program: `C:\oa\residencyd.exe`, Account: bindAccount}
	holding := acquired(t, book, owner, instrument.Card0, 8*gib)
	borrower := newHolder(t, book, in, "modelhostd", 4*gib, manual)
	if got := book.AddBorrower(context.Background(), owner, boundPeer(), holding, borrower.lease, programOf(book, borrower.lease)); got.Outcome != wire.GroupChangeOutcomeApplied {
		t.Fatalf("add: %+v", got)
	}
	if got := book.YieldBorrowers(context.Background(), owner, boundPeer(), holding, "chunk 3 damaged"); got.Outcome != wire.GroupChangeOutcomeApplied || got.Borrowers != 1 {
		t.Fatalf("yield borrowers: %+v", got)
	}
	request := borrower.request(t)
	if request.Lease != borrower.lease || request.Reason != owner.Program {
		t.Fatalf("request %+v", request)
	}
	borrower.free()
	book.Answer(borrower.who, request.ID, wire.YieldAnswerYielded, "")
	deadline := time.Now().Add(5 * time.Second)
	for book.hasBorrowers(holding) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if book.hasBorrowers(holding) {
		t.Fatal("a confirmed yield left the borrower in the group")
	}
}

// importingPDH is the Windows counters as the 2b measurement recorded them:
// rows by PID with no creation identity, and an imported allocation counted
// in the importer's figure too (importAttribution).
type importingPDH struct{ *fake }

func (importingPDH) VerifiedProcessSamples() bool { return false }
func (importingPDH) AttributesImports() bool      { return true }

type sharedImportingPDH struct{ importingPDH }

func (sharedImportingPDH) PoolOf(resource string) string {
	if resource == instrument.Card0 {
		return instrument.Memory
	}
	return ""
}

// importBook is a 100 GiB pool with model residency's 10 GiB holding and
// a 4 GiB engine lease. The bound engine's handle and counter row each
// measure 14 GiB. Those figures are consistent with a 10 GiB import.
func importBook(t *testing.T, in instrument.Instrument, f *fake, holdingResource, borrowerResource string) (*Book, Subject, string, string) {
	t.Helper()
	started := time.Now().Add(-time.Minute)
	processes := map[int]instrument.ProcessInfo{
		700: {PID: 700, StartID: "parent-A", BootID: "test-boot", StartTicks: 100, Started: started, Account: bindAccount},
		701: {PID: 701, ParentPID: 700, StartID: "child-A", BootID: "test-boot", StartTicks: 101, Started: started.Add(time.Second), Account: bindAccount},
	}
	book, err := OpenBook(BookOptions{Table: NewTable(in, nil, time.Nanosecond), Hold: (&lendGate{}).check,
		Yield: permitYield, Standing: permitStanding,
		ChildUsage: func(pid int, start string) (int64, error) {
			if pid != 701 || start != "child-A" {
				return 0, errors.New("not the bound engine")
			}
			return 14 * gib, nil
		},
		InspectProcess: func(pid int) (instrument.ProcessInfo, error) {
			info, ok := processes[pid]
			if !ok {
				return instrument.ProcessInfo{}, errors.New("process cannot be inspected")
			}
			return info, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	owner := Subject{Program: `C:\oa\residencyd.exe`, Account: bindAccount}
	holding := acquired(t, book, owner, holdingResource, 10*gib)
	engine := acquired(t, book, modelhost(bindAccount), borrowerResource, 4*gib)
	if got := book.bindProcess(t.Context(), modelhost(bindAccount), identity.Process{PID: 700, StartTime: started}, engine, 701,
		func() error { return nil }).Outcome; got != wire.ProcessBindOutcomeBound {
		t.Fatalf("bind outcome %s", got)
	}
	f.mu.Lock()
	f.samples = []instrument.Sample{
		{PID: 600, Program: owner.Program, Account: bindAccount, Amount: 10 * gib},
		{PID: 701, Program: `C:\oa\engines\llama-server.exe`, Account: bindAccount, Amount: 14 * gib},
	}
	f.mu.Unlock()
	return book, owner, holding, engine
}

func TestOfferedDeviceHoldingKeepsBorrowersFullMeasuredCharge(t *testing.T) {
	for _, tc := range []struct {
		name        string
		resource    string
		counterOnly bool
	}{
		{name: "handle", resource: instrument.Card0},
		{name: "confirmed counter row", resource: instrument.Card0, counterOnly: true},
		{name: "shared memory", resource: instrument.Memory},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := card(100 * gib)
			var in instrument.Instrument = importingPDH{f}
			if tc.resource == instrument.Memory {
				f.offers = append(f.offers, instrument.Memory)
				in = sharedImportingPDH{importingPDH{f}}
			}
			book, owner, holding, engine := importBook(t, in, f, instrument.Card0, tc.resource)
			if tc.counterOnly {
				book.child = func(int, string) (int64, error) { return 0, errors.New("fixture handle unavailable") }
			}
			if free, err := book.Free(tc.resource, true); err != nil || free != 76*gib {
				t.Fatalf("before offer, free %d GiB, %v, want 76", free/gib, err)
			}
			got := book.AddBorrower(context.Background(), owner, boundPeer(), holding, engine, programOf(book, engine))
			if got.Outcome != wire.GroupChangeOutcomeApplied || got.Borrowers != 1 || !book.hasBorrowers(holding) {
				t.Fatalf("offer did not retain the borrower in its group: %+v", got)
			}
			if free, err := book.Free(tc.resource, true); err != nil || free != 76*gib {
				t.Fatalf("after offer, free %d GiB, %v, want 76", free/gib, err)
			}
			reading, err := f.Read(tc.resource)
			if err != nil {
				t.Fatal(err)
			}
			book.mu.Lock()
			basis := book.creditBasisLocked(tc.resource, book.now())
			charged := book.attributeCredit(basis.bound, basis.borrowed(), 24*gib, reading.Samples)
			book.mu.Unlock()
			if charged.held != 24*gib || charged.measured[owner] != 10*gib || charged.measured[modelhost(bindAccount)] != 14*gib {
				t.Fatalf("after offer, aggregate charge %d GiB and measured charges %v, want 24 GiB total, 10 GiB owner, 14 GiB borrower", charged.held/gib, charged.measured)
			}
		})
	}
}

// The existing non-device credit counts 10 GiB at the holding and 4 GiB
// at the borrower when the instrument attributes imports (RES-L13).
func TestNonDeviceImportedMemoryIsCreditedOnce(t *testing.T) {
	f := card(100 * gib)
	f.offers = []string{instrument.Memory}
	book, owner, holding, engine := importBook(t, importingPDH{f}, f, instrument.Memory, instrument.Memory)
	// Before the engine is a member its import counts twice: 100 - 24 = 76.
	if free, err := book.Free(instrument.Memory, true); err != nil || free != 76*gib {
		t.Fatalf("free %d GiB before grouping, %v; want 76", free/gib, err)
	}
	if got := book.AddBorrower(context.Background(), owner, boundPeer(), holding, engine, programOf(book, engine)); got.Outcome != wire.GroupChangeOutcomeApplied {
		t.Fatalf("add: %+v", got)
	}
	if free, err := book.Free(instrument.Memory, true); err != nil || free != 86*gib {
		t.Fatalf("free %d GiB, %v; want 86", free/gib, err)
	}
	// The credit floors at zero: an engine measured below what it borrows
	// is charged nothing for its process, and its own lease still counts.
	f.mu.Lock()
	f.samples[1].Amount = 6 * gib
	f.mu.Unlock()
	book.child = func(int, string) (int64, error) { return 6 * gib, nil }
	// 100 - 10 residencyd - 0 engine - 4 unoccupied engine lease = 86.
	if free, err := book.Free(instrument.Memory, true); err != nil || free != 86*gib {
		t.Fatalf("free %d GiB with the floor, %v; want 86", free/gib, err)
	}
}

// An instrument without the recorded attribution credits a borrower its
// measured bytes unchanged (RES-L13).
func TestImportCreditNeedsTheRecordedAttribution(t *testing.T) {
	f := card(100 * gib)
	f.offers = []string{instrument.Memory}
	book, owner, holding, engine := importBook(t, pdhFake{f}, f, instrument.Memory, instrument.Memory)
	if got := book.AddBorrower(context.Background(), owner, boundPeer(), holding, engine, programOf(book, engine)); got.Outcome != wire.GroupChangeOutcomeApplied {
		t.Fatalf("add: %+v", got)
	}
	if free, err := book.Free(instrument.Memory, true); err != nil || free != 76*gib {
		t.Fatalf("free %d GiB, %v; want 76", free/gib, err)
	}
}

// programOf is the program that holds lease, as the lender names the
// borrowing program from the identity bound to its Borrow call.
func programOf(book *Book, lease string) string {
	book.mu.Lock()
	defer book.mu.Unlock()
	if live, ok := book.leases[lease]; ok {
		return live.Program
	}
	return ""
}
