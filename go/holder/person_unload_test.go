package holder

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	res "github.com/openabstractions/abstraction-resource/go/client"
)

const panelProgram = `C:\Program Files\OpenAbstractions\Abstraction Panel.exe`

type answered struct {
	answer res.YieldAnswer
	why    string
}

// The person's unload of a model under KeepLoaded holds new calls back,
// waits for the running call however long it takes, then stops the model
// with its reason as the cause, naming the asker's program. An ordinary
// yield in the same state gives up after YieldWait; the unload outlives
// it. The calls held back pass once the model stopped, to load it again,
// and a later unload waits for them as for running calls.
func TestPersonUnloadWaitsForTheRunningCallThenStops(t *testing.T) {
	var inFlight atomic.Int32
	heard := &stops{}
	h, err := New(Options{Leases: &testLeases{}, Resource: "card:0", KeepLoaded: true, YieldWait: 20 * time.Millisecond,
		InFlight: func(string) int { return int(inFlight.Load()) }, OnStop: heard.heard})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	owned := &testOwned{alive: true, stop: true}
	if err := h.Ensure(context.Background(), "chat", prepare(owned)); err != nil {
		t.Fatal(err)
	}
	lease, _ := h.Snapshot("chat")
	reason := res.UnloadReason(true, panelProgram)
	inFlight.Store(1)
	unloaded := make(chan answered, 1)
	go func() {
		answer, why := h.Yield(res.YieldRequest{Resource: "card:0", Lease: lease, Amount: 4096, Reason: reason})
		unloaded <- answered{answer, why}
	}()
	// An ordinary yield started after the unload gives up after its
	// YieldWait while the call runs; the unload still waits.
	if answer, _ := h.Yield(res.YieldRequest{Resource: "card:0", Lease: lease, Amount: 4096}); answer != res.YieldAnswerRefused {
		t.Fatalf("an ordinary yield during a running call answered %s", answer)
	}
	select {
	case got := <-unloaded:
		t.Fatalf("the unload answered %s (%s) while a call ran", got.answer, got.why)
	default:
	}
	if !owned.Alive() {
		t.Fatal("the unload stopped the model during its running call")
	}
	// Two new calls are held back behind the unload; InFlight counts them
	// from before Pass.
	passed := make(chan error, 2)
	inFlight.Store(3)
	for range 2 {
		go func() { passed <- h.Pass(context.Background(), "chat") }()
	}
	waitGated(t, h, "chat", 2)
	inFlight.Store(2)
	got := <-unloaded
	if got.answer != res.YieldAnswerYielded || owned.Alive() {
		t.Fatalf("unload after the call: %s (%s), alive %t", got.answer, got.why, owned.Alive())
	}
	if stops := heard.list(); len(stops) != 1 || stops[0] != "chat "+reason+" 4096" {
		t.Fatalf("stops heard %v", stops)
	}
	for range 2 {
		if err := <-passed; err != nil {
			t.Fatalf("a call held back behind the unload: %v", err)
		}
	}
	// The held calls load the model again; a later unload waits for them.
	again := &testOwned{alive: true, stop: true}
	if err := h.Ensure(context.Background(), "chat", prepare(again)); err != nil {
		t.Fatal(err)
	}
	lease, _ = h.Snapshot("chat")
	later := make(chan answered, 1)
	go func() {
		answer, why := h.Yield(res.YieldRequest{Resource: "card:0", Lease: lease, Amount: 4096, Reason: reason})
		later <- answered{answer, why}
	}()
	waitGateRaised(t, h, "chat")
	if !again.Alive() {
		t.Fatal("a later unload stopped the model under the calls the earlier one held")
	}
	inFlight.Store(0)
	if got := <-later; got.answer != res.YieldAnswerYielded {
		t.Fatalf("the later unload: %s (%s)", got.answer, got.why)
	}
}

// An app's unload holds back no call: a new call passes at once, and the
// model stops at the first moment no call runs or waits. The stop's cause
// names the app.
func TestAppUnloadHoldsBackNoCall(t *testing.T) {
	var inFlight atomic.Int32
	heard := &stops{}
	h, err := New(Options{Leases: &testLeases{}, Resource: "card:0", KeepLoaded: true, YieldWait: 20 * time.Millisecond,
		InFlight: func(string) int { return int(inFlight.Load()) }, OnStop: heard.heard})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	owned := &testOwned{alive: true, stop: true}
	if err := h.Ensure(context.Background(), "chat", prepare(owned)); err != nil {
		t.Fatal(err)
	}
	lease, _ := h.Snapshot("chat")
	reason := res.UnloadReason(false, `C:\agents\agent.exe`)
	inFlight.Store(1)
	unloaded := make(chan answered, 1)
	go func() {
		answer, why := h.Yield(res.YieldRequest{Resource: "card:0", Lease: lease, Amount: 4096, Reason: reason})
		unloaded <- answered{answer, why}
	}()
	for range 2 {
		if err := h.Pass(context.Background(), "chat"); err != nil {
			t.Fatal(err)
		}
	}
	if !owned.Alive() {
		t.Fatal("an app's unload stopped the model during a call")
	}
	inFlight.Store(0)
	got := <-unloaded
	if got.answer != res.YieldAnswerYielded || owned.Alive() {
		t.Fatalf("the app's unload: %s (%s), alive %t", got.answer, got.why, owned.Alive())
	}
	if stops := heard.list(); len(stops) != 1 || stops[0] != "chat "+reason+" 4096" {
		t.Fatalf("stops heard %v", stops)
	}
}

// The person's unload raises an app's open unload of the same lease: under
// steady calls the app's holds nothing back, the person's request then
// holds new calls back, the model stops at the end of the running call
// with the person's cause, and both requests answer yielded.
func TestPersonRequestRaisesAnOpenAppUnload(t *testing.T) {
	var inFlight atomic.Int32
	heard := &stops{}
	h, err := New(Options{Leases: &testLeases{}, Resource: "card:0", KeepLoaded: true, YieldWait: 20 * time.Millisecond,
		InFlight: func(string) int { return int(inFlight.Load()) }, OnStop: heard.heard})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	owned := &testOwned{alive: true, stop: true}
	if err := h.Ensure(context.Background(), "chat", prepare(owned)); err != nil {
		t.Fatal(err)
	}
	lease, _ := h.Snapshot("chat")
	app := res.UnloadReason(false, `C:\agents\agent.exe`)
	person := res.UnloadReason(true, panelProgram)
	inFlight.Store(1)
	answers := make(chan answered, 2)
	yield := func(reason string) {
		answer, why := h.Yield(res.YieldRequest{Resource: "card:0", Lease: lease, Amount: 4096, Reason: reason})
		answers <- answered{answer, why}
	}
	go yield(app)
	for range 2 {
		if err := h.Pass(context.Background(), "chat"); err != nil {
			t.Fatal(err)
		}
	}
	go yield(person)
	waitGateRaised(t, h, "chat")
	passed := make(chan error, 1)
	inFlight.Store(2)
	go func() { passed <- h.Pass(context.Background(), "chat") }()
	waitGated(t, h, "chat", 1)
	if !owned.Alive() {
		t.Fatal("the model stopped during the running call")
	}
	inFlight.Store(1)
	for range 2 {
		if got := <-answers; got.answer != res.YieldAnswerYielded {
			t.Fatalf("an unload answered %s (%s)", got.answer, got.why)
		}
	}
	if owned.Alive() {
		t.Fatal("the model stayed")
	}
	if stops := heard.list(); len(stops) != 1 || stops[0] != "chat "+person+" 4096" {
		t.Fatalf("stops heard %v", stops)
	}
	if err := <-passed; err != nil {
		t.Fatalf("the call held back: %v", err)
	}
}

// waitGated waits until count admissions wait at name's gate.
func waitGated(t *testing.T, h *Holder, name string, count int) {
	t.Helper()
	s := h.get(name)
	deadline := time.Now().Add(eventWait(t))
	for {
		s.startedMu.Lock()
		gated := s.gated
		s.startedMu.Unlock()
		if gated == count {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d admissions at the gate, want %d", gated, count)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitGateRaised waits until a yield holds name's gate up.
func waitGateRaised(t *testing.T, h *Holder, name string) {
	t.Helper()
	s := h.get(name)
	deadline := time.Now().Add(eventWait(t))
	for {
		s.startedMu.Lock()
		raised := s.gate != nil
		s.startedMu.Unlock()
		if raised {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no yield raised the gate")
		}
		time.Sleep(time.Millisecond)
	}
}
