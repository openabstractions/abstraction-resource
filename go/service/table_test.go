package service

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

// fake is an instrument whose readings the test writes, counting how often it
// was asked so the age bound and fresh can be told apart.
// A lease test changes the samples while the book is reading them, which is
// what a real unload does to a real instrument, so the readings are guarded.
type fake struct {
	mu      sync.Mutex
	name    string
	offers  []string
	reads   int
	samples []instrument.Sample
	cap     int64
	at      time.Time
	err     error
}

func (f *fake) Name() string                 { return f.name }
func (f *fake) Resources() []string          { return f.offers }
func (f *fake) VerifiedProcessSamples() bool { return true }
func (f *fake) Read(resource string) (instrument.Reading, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.err != nil {
		return instrument.Reading{}, f.err
	}
	samples := append([]instrument.Sample(nil), f.samples...)
	return instrument.Reading{Resource: resource, Capacity: f.cap, Samples: samples, At: f.at}, nil
}

// The measured rows of the APU run: two loaded models, two llama-server
// processes, one row each (research/resources/MEASUREMENT-2026-09-22.md state
// (c)). held is their sum and nothing else's, and both carry evidence
// verified with the account the process token named.
func TestHoldersReportsMeasuredRowsAsVerified(t *testing.T) {
	at := time.Date(2026, 9, 22, 10, 17, 57, 0, time.UTC)
	in := &fake{name: instrument.NameWindowsGPUCounters, offers: []string{instrument.Card0}, at: at,
		samples: []instrument.Sample{
			{PID: 28188, Program: `C:\lms\llama-server.exe`, Account: "S-1-5-21-7-1001", Amount: 21247127552},
			{PID: 50932, Program: `C:\lms\llama-server.exe`, Account: "S-1-5-21-7-1001", Amount: 18560939827},
		}}
	table := NewTable(in, nil, time.Second)
	state, err := table.Holders(instrument.Card0, false)
	if err != nil {
		t.Fatal(err)
	}
	if state.Instrument != instrument.NameWindowsGPUCounters || state.Resource != instrument.Card0 {
		t.Fatalf("state %+v", state)
	}
	if len(state.Holders) != 2 {
		t.Fatalf("two loaded models gave %d rows: %+v", len(state.Holders), state.Holders)
	}
	if state.Held != 21247127552+18560939827 {
		t.Fatalf("held %d is not the sum of the two verified rows", state.Held)
	}
	for _, row := range state.Holders {
		if row.Evidence != wire.EvidenceVerified {
			t.Fatalf("a measured row is %s: %+v", row.Evidence, row)
		}
		if row.Account != "S-1-5-21-7-1001" || row.Program != `C:\lms\llama-server.exe` {
			t.Fatalf("row lost its subject: %+v", row)
		}
	}
	if state.Observed != "2026-09-22T10:17:57.000000Z" {
		t.Fatalf("observed %q is not the instrument's own reading time", state.Observed)
	}
}

// A process the platform would not name keeps its process image and an empty
// account. Nothing is invented (CONTRACT.md RES-T1).
func TestHoldersKeepsTheImageOfAnUnattributableProcess(t *testing.T) {
	in := &fake{name: instrument.NameWindowsGPUCounters, at: time.Now(),
		samples: []instrument.Sample{{PID: 4, Image: "System", Amount: 1 << 30}}}
	state, err := NewTable(in, nil, time.Second).Holders(instrument.Card0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Holders) != 1 || state.Holders[0].Program != "System" || state.Holders[0].Account != "" {
		t.Fatalf("unattributable row: %+v", state.Holders)
	}
	if state.Holders[0].Evidence != wire.EvidenceVerified {
		t.Fatalf("the instrument measured it, so it is verified: %+v", state.Holders[0])
	}
}

// A claim carries no amount the instrument did not measure, and it does not
// move held (CONTRACT.md RES-T3).
func TestClaimedRowsCarryNoAmountAndDoNotMoveHeld(t *testing.T) {
	in := &fake{name: instrument.NameWindowsGPUCounters, at: time.Now(),
		samples: []instrument.Sample{{PID: 1, Program: `C:\lms\llama-server.exe`, Amount: 17 << 30}}}
	since := time.Date(2026, 9, 22, 10, 15, 41, 0, time.UTC)
	claims := func() []Claim {
		return []Claim{{Resource: instrument.Card0, Program: "host:lmstudio", Detail: "gemma-4-26b", Since: since},
			{Resource: "memory", Program: "host:ollama", Detail: "qwen3"}}
	}
	state, err := NewTable(in, claims, time.Second).Holders(instrument.Card0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Holders) != 2 {
		t.Fatalf("one measured row and one claim of card:0 give %d rows: %+v", len(state.Holders), state.Holders)
	}
	claimed := state.Holders[1]
	if claimed.Evidence != wire.EvidenceClaimed || claimed.Amount != 0 || claimed.Detail != "gemma-4-26b" {
		t.Fatalf("claimed row: %+v", claimed)
	}
	if claimed.Since != "2026-09-22T10:15:41.000000Z" {
		t.Fatalf("claimed since %q", claimed.Since)
	}
	if state.Held != 17<<30 {
		t.Fatalf("held %d moved with a claim", state.Held)
	}
}

// A sample inside the age bound stands; fresh reads the instrument again
// whatever its age.
func TestFreshReadsAgainAndTheAgeBoundDoesNot(t *testing.T) {
	now := time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)
	in := &fake{name: instrument.NameWindowsGPUCounters, at: now}
	table := NewTable(in, nil, 2*time.Second)
	table.now = func() time.Time { return now }

	if _, err := table.Holders(instrument.Card0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := table.Holders(instrument.Card0, false); err != nil {
		t.Fatal(err)
	}
	if in.reads != 1 {
		t.Fatalf("a second read inside the age bound asked the instrument %d times", in.reads)
	}
	if _, err := table.Holders(instrument.Card0, true); err != nil {
		t.Fatal(err)
	}
	if in.reads != 2 {
		t.Fatalf("fresh did not read the instrument again: %d reads", in.reads)
	}
	now = now.Add(3 * time.Second)
	in.at = now
	if _, err := table.Holders(instrument.Card0, false); err != nil {
		t.Fatal(err)
	}
	if in.reads != 3 {
		t.Fatalf("a sample past the age bound was served anyway: %d reads", in.reads)
	}
}

func TestTableCreditCaptureAndBoundedRemeasurement(t *testing.T) {
	for _, tt := range []struct {
		name       string
		fresh      bool
		current    []bool
		failRetry  bool
		noPool     bool
		wantReads  int
		wantCredit string
	}{
		{"current_first", true, []bool{true}, false, false, 1, "lease-first"},
		{"cached_first_then_current", false, []bool{false, true}, false, false, 1, "lease-second"},
		{"twice_displaced", true, []bool{false, false}, false, false, 2, ""},
		{"twice_displaced_without_pool", true, []bool{false, false}, false, true, 2, ""},
		{"retry_read_error", true, []bool{false, true}, true, false, 2, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)
			in := &fake{name: instrument.NameWindowsGPUCounters, at: now, cap: 70,
				samples: []instrument.Sample{{Program: "first", Amount: 10}}}
			if tt.noPool {
				in.cap = 0
			}
			readingFailed := errors.New("instrument read failed")
			claims := 0
			table := NewTable(in, func() []Claim {
				claims++
				return []Claim{
					{Resource: instrument.Memory, Program: "another-pool"},
					{Resource: instrument.Card0, Program: "holder", Lease: "lease-claimed", Amount: 3},
				}
			}, DefaultAge)
			table.now = func() time.Time { return now }
			if !tt.fresh {
				if _, err := table.read(instrument.Card0, true); err != nil {
					t.Fatal(err)
				}
			}
			before := in.reads
			captures, credits, surveys := 0, 0, 0
			table.SetRefresh(func() {
				surveys++
				if captures != 1 || in.reads != before {
					t.Fatal("refresh ran outside the first captured attempt")
				}
			})
			table.prepareCredit = func(resource string) tableCredit {
				attempt := captures
				captures++
				wantBefore := before
				if attempt > 0 && tt.fresh {
					wantBefore++
				}
				if resource != instrument.Card0 || in.reads != wantBefore || captures > len(tt.current) {
					t.Fatalf("unexpected capture %d for %q after %d reads", captures, resource, in.reads)
				}
				program, lease := "first", "lease-first"
				if attempt > 0 {
					program, lease = "second", "lease-second"
					in.at, in.cap = now.Add(time.Second), 90
					if tt.noPool {
						in.cap = 0
					}
					in.samples = []instrument.Sample{{Program: program, Amount: 20}}
					if tt.failRetry {
						in.err = readingFailed
					}
				}
				return func(samples []instrument.Sample) ([]string, bool) {
					credits++
					if len(samples) != 1 || samples[0].Program != program || claims != 0 {
						t.Fatalf("wrong samples or ordering for captured attempt %d: %+v", attempt, samples)
					}
					return []string{lease}, tt.current[attempt]
				}
			}
			state, err := table.Holders(instrument.Card0, tt.fresh)
			wantSurveys := 0
			if tt.fresh {
				wantSurveys = 1
			}
			if captures != len(tt.current) || in.reads-before != tt.wantReads || surveys != wantSurveys {
				t.Fatalf("captures=%d reads=%d refreshes=%d", captures, in.reads-before, surveys)
			}
			if tt.failRetry {
				if !errors.Is(err, readingFailed) || credits != 1 || claims != 0 {
					t.Fatal("a failed retry did not retain the instrument error", err, credits, claims)
				}
				return
			}
			if err != nil || credits != captures || claims != 1 || len(state.Holders) != 2 {
				t.Fatal(state, err, credits, claims)
			}
			program, amount := "first", int64(10)
			if captures == 2 {
				program, amount = "second", 20
			}
			if state.Observed != stamp(in.at) || state.Capacity != in.cap || state.Held != amount ||
				state.Holders[0].Program != program || state.Holders[0].Amount != amount ||
				state.Holders[0].Evidence != wire.EvidenceVerified || state.Holders[0].Lease != tt.wantCredit {
				t.Fatal("selected measurement or credits changed", state)
			}
			if claim := state.Holders[1]; claim.Evidence != wire.EvidenceClaimed || claim.Lease != "lease-claimed" || claim.Amount != 3 {
				t.Fatal("the measured-row retry changed an independent claim", claim)
			}
		})
	}
}

// A fresh read asks the refresh hook for a new survey before it reads claims,
// so a claimed host: row the survey no longer reports is gone from a fresh
// read; a caller that did not ask for fresh still sees the row the last
// survey found (CONTRACT.md RES-T3).
func TestFreshAsksRefreshBeforeItReadsClaims(t *testing.T) {
	loaded := true
	claims := func() []Claim {
		if !loaded {
			return nil
		}
		return []Claim{{Resource: instrument.Card0, Program: "host:lmstudio", Detail: "gemma-4-26b"}}
	}
	surveys := 0
	table := NewTable(instrument.None(), claims, time.Second)
	table.SetRefresh(func() {
		surveys++
		// The survey this stands in for is what a real yield would make the
		// next one see: the host no longer lists the model resident.
		loaded = false
	})

	state, err := table.Holders(instrument.Card0, false)
	if err != nil {
		t.Fatal(err)
	}
	if surveys != 0 {
		t.Fatalf("a read that did not ask for fresh provoked %d surveys", surveys)
	}
	if len(state.Holders) != 1 {
		t.Fatalf("the row from the last survey should still stand: %+v", state.Holders)
	}

	state, err = table.Holders(instrument.Card0, true)
	if err != nil {
		t.Fatal(err)
	}
	if surveys != 1 {
		t.Fatalf("fresh should have asked the refresh hook once: %d", surveys)
	}
	if len(state.Holders) != 0 {
		t.Fatalf("fresh should show the claim gone after the survey cleared it: %+v", state.Holders)
	}
}

// A table given no refresh hook behaves exactly as before: fresh still
// rereads the instrument, and claims are still read on every call.
func TestFreshWithNoRefreshHookStillReadsClaims(t *testing.T) {
	calls := 0
	claims := func() []Claim {
		calls++
		return []Claim{{Resource: instrument.Card0, Program: "host:lmstudio", Detail: "gemma-4-26b"}}
	}
	table := NewTable(instrument.None(), claims, time.Second)
	if _, err := table.Holders(instrument.Card0, true); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("claims should be read once per Holders call: %d", calls)
	}
}

// With no instrument the table is the claims and says so, and every row is
// claimed (CONTRACT.md RES-T2).
func TestNoInstrumentLeavesEveryRowClaimed(t *testing.T) {
	claims := func() []Claim {
		return []Claim{{Resource: instrument.Card0, Program: "host:lmstudio", Detail: "gemma-4-26b"}}
	}
	table := NewTable(nil, claims, time.Second)
	state, err := table.Holders(instrument.Card0, true)
	if err != nil {
		t.Fatal(err)
	}
	// The capacity is the machine's own figure, never unknown (RES-L2).
	if state.Instrument != instrument.NameNone || state.Held != 0 || state.Capacity != instrument.SharedCardCapacity(instrument.MachineMemory()) {
		t.Fatalf("state %+v", state)
	}
	if len(state.Holders) != 1 || state.Holders[0].Evidence != wire.EvidenceClaimed {
		t.Fatalf("rows %+v", state.Holders)
	}
}

// Resources is what the instrument measures and what the claims name, each
// once.
func TestResourcesUnionOfInstrumentAndClaims(t *testing.T) {
	in := &fake{name: instrument.NameWindowsGPUCounters, offers: []string{instrument.Card0}, at: time.Now()}
	claims := func() []Claim {
		return []Claim{{Resource: instrument.Card0}, {Resource: "memory"}, {Resource: "memory"}}
	}
	list, err := NewTable(in, claims, time.Second).Resources()
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Resources) != 2 || list.Resources[0] != instrument.Card0 || list.Resources[1] != "memory" {
		t.Fatalf("resources %v", list.Resources)
	}
}

// The own-rows rule, as the host applies it to a refused caller: the rows of
// the caller's program and nothing else (CONTRACT.md RES-T4).
func TestOwnKeepsOnlyTheCallersProgram(t *testing.T) {
	caller := filepath.Join(t.TempDir(), "lms", "llama-server.exe")
	other := filepath.Join(t.TempDir(), "comfy", "python.exe")
	rows := []wire.Holder{
		{Program: caller, Amount: 17 << 30, Evidence: wire.EvidenceVerified},
		{Program: other, Amount: 5 << 30, Evidence: wire.EvidenceVerified},
		{Program: caller, Amount: 19 << 30, Evidence: wire.EvidenceVerified},
	}
	kept := own(rows, caller, "")
	if len(kept) != 2 {
		t.Fatalf("a program with two processes sees %d of its own rows: %+v", len(kept), kept)
	}
	if len(own(rows, filepath.Join(t.TempDir(), "other", "app.exe"), "")) != 0 {
		t.Fatal("a program with no hold saw somebody else's row")
	}
}

func TestOwnKeepsBoundImageAndPackagedSubjectClaims(t *testing.T) {
	image := self(t)
	subject := "msix:Example_abcdefghijklm"
	rows := []wire.Holder{
		{Program: image, Evidence: wire.EvidenceVerified},
		{Program: subject, Evidence: wire.EvidenceClaimed},
		{Program: filepath.Join(t.TempDir(), "other.exe"), Evidence: wire.EvidenceVerified},
		{Program: "host:other", Evidence: wire.EvidenceClaimed},
	}
	kept := own(rows, subject, image)
	if len(kept) != 2 || kept[0].Program != image || kept[1].Program != subject {
		t.Fatalf("a packaged caller read rows outside its bound image and subject: %+v", kept)
	}
}
