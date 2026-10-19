package holder

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	res "github.com/openabstractions/abstraction-resource/go/client"
)

// stops records each stop OnStop hears.
type stops struct {
	mu   sync.Mutex
	seen []string
}

func (s *stops) heard(name, cause string, amount int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, name+" "+cause+" "+strconv.FormatInt(amount, 10))
}

func (s *stops) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
}

// A resident under KeepLoaded has no idle deadline. A day
// without use unloads nothing, the keeper arms no idle timer, and Loaded
// names no unload time.
func TestResidentStaysLoadedWithoutDeadline(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	heard := &stops{}
	h, err := New(Options{Leases: &testLeases{}, Resource: "card:0", KeepLoaded: true, Now: clock, OnStop: heard.heard})
	if err != nil {
		t.Fatal(err)
	}
	owned := newExitingOwned()
	if err := h.Ensure(context.Background(), "chat", exitingBy(owned)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(24 * time.Hour)
	mu.Unlock()
	h.sweep()
	if !owned.Alive() || len(h.Residents()) != 1 || len(heard.list()) != 0 {
		t.Fatalf("after a quiet day: alive %t, residents %v, stops %v", owned.Alive(), h.Residents(), heard.list())
	}
	h.mu.Lock()
	for _, e := range h.leases {
		e.lasting = true
	}
	h.mu.Unlock()
	if due, found := h.next(clock()); found {
		t.Fatalf("an idle resident armed a timer due in %s", due)
	}
}

// A competing request reclaims a resident only while no call
// on it runs or waits. A call admitted and waiting keeps it: the yield is
// refused, the engine runs on, and no gate holds the call back. Once the
// call ends the next yield takes it and the stop is heard with its cause
// and bytes.
func TestYieldRefusedWhileACallWaits(t *testing.T) {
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
	inFlight.Store(1)
	answer, why := h.Yield(res.YieldRequest{Resource: "card:0", Lease: lease, Amount: 4096})
	if answer != res.YieldAnswerRefused || !owned.Alive() {
		t.Fatalf("yield while a call waits: %s (%s), alive %t", answer, why, owned.Alive())
	}
	passed := make(chan error, 1)
	go func() { passed <- h.Pass(context.Background(), "chat") }()
	select {
	case err := <-passed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(eventWait(t)):
		t.Fatal("an admission waited behind the refused yield")
	}
	inFlight.Store(0)
	if answer, why := h.Yield(res.YieldRequest{Resource: "card:0", Lease: lease, Amount: 4096}); answer != res.YieldAnswerYielded {
		t.Fatalf("yield after the call: %s (%s)", answer, why)
	}
	if got := heard.list(); len(got) != 1 || got[0] != "chat yield 4096" {
		t.Fatalf("stops heard %v", got)
	}
}

// The operating system's memory-pressure notice takes every
// resident nothing uses and leaves a resident whose call runs.
func TestMemoryPressureNoticeYieldsIdleResident(t *testing.T) {
	heard := &stops{}
	h, err := New(Options{Leases: &testLeases{}, Resource: "card:0", KeepLoaded: true, OnStop: heard.heard})
	if err != nil {
		t.Fatal(err)
	}
	quiet, busy := &testOwned{alive: true, stop: true}, &testOwned{alive: true, stop: true}
	if err := h.Ensure(context.Background(), "quiet", prepare(quiet)); err != nil {
		t.Fatal(err)
	}
	end, err := h.Begin(context.Background(), "busy")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	if err := h.Ensure(context.Background(), "busy", prepare(busy)); err != nil {
		t.Fatal(err)
	}
	got := h.YieldIdle("memory pressure")
	if len(got) != 1 || got[0] != "quiet" || quiet.Alive() || !busy.Alive() {
		t.Fatalf("unloaded %v; quiet alive %t, busy alive %t", got, quiet.Alive(), busy.Alive())
	}
	if stops := heard.list(); len(stops) != 1 || stops[0] != "quiet memory pressure 4096" {
		t.Fatalf("stops heard %v", stops)
	}
}

// A need that found a call running is applied at the holder's next pass
// after calls counted only by InFlight end; a need that passed meanwhile
// does not take the resident.
func TestNeedWaitsForCallsAndLapsesWhenItPasses(t *testing.T) {
	var inFlight atomic.Int32
	stopped := make(chan string, 4)
	h, err := New(Options{Leases: &testLeases{}, Resource: "card:0", KeepLoaded: true, Renew: time.Millisecond,
		InFlight: func(string) int { return int(inFlight.Load()) },
		OnStop:   func(name, cause string, _ int64) { stopped <- name + " " + cause }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	running := make(chan struct{})
	go func() { defer close(running); h.Run(ctx) }()
	defer func() { cancel(); <-running }()
	chat := &testOwned{alive: true, stop: true}
	if err := h.Ensure(context.Background(), "chat", prepare(chat)); err != nil {
		t.Fatal(err)
	}
	inFlight.Store(1)
	var standing atomic.Bool
	if got := h.YieldIdleWhile("power saving", standing.Load); len(got) != 0 {
		t.Fatalf("a resident in use was taken: %v", got)
	}
	if got := h.YieldIdle("memory pressure"); len(got) != 0 {
		t.Fatalf("a resident in use was taken: %v", got)
	}
	inFlight.Store(0)
	select {
	case got := <-stopped:
		if got != "chat memory pressure" {
			t.Fatalf("stopped %q", got)
		}
	case <-time.After(eventWait(t)):
		t.Fatal("the need was not applied when the calls ended")
	}

	lapsed := &testOwned{alive: true, stop: true}
	end, err := h.Begin(context.Background(), "lapsed")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Ensure(context.Background(), "lapsed", prepare(lapsed)); err != nil {
		t.Fatal(err)
	}
	if got := h.YieldIdleWhile("power saving", standing.Load); len(got) != 0 {
		t.Fatalf("a resident in use was taken: %v", got)
	}
	end()
	if !lapsed.Alive() {
		t.Fatal("a need that passed took the resident when its call ended")
	}
}

// A GPU reset logs one stop for each model it loses.
func TestGPUResetHearsOneStopPerModel(t *testing.T) {
	heard := &stops{}
	h, err := New(Options{Leases: &testLeases{}, Resource: "card:0", KeepLoaded: true, OnStop: heard.heard})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Ensure(context.Background(), "chat", prepare(&testOwned{alive: true, stop: true})); err != nil {
		t.Fatal(err)
	}
	h.LoseAll("engine:gpu-reset")
	if got := heard.list(); len(got) != 1 || got[0] != "chat engine:gpu-reset 4096" {
		t.Fatalf("stops heard %v", got)
	}
}

// A model whose load is under way when a load-time pressure check frees the
// quiet residents stays loaded after its call ends: the check marks nothing
// for later (provider MODELHOST-H8). A model that holds the level up by
// itself is then never reloaded for every answer.
func TestYieldQuietLeavesALoadingResidentLoaded(t *testing.T) {
	var h *Holder
	freed := make(chan []string, 1)
	h, err := New(Options{Leases: &testLeases{}, Resource: "card:0", KeepLoaded: true,
		Admit: func(context.Context, string) error {
			select {
			case freed <- h.YieldQuiet("memory pressure"):
			default:
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	chat := &testOwned{alive: true, stop: true}
	end, err := h.Begin(context.Background(), "chat")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Ensure(context.Background(), "chat", prepare(chat)); err != nil {
		t.Fatal(err)
	}
	if got := <-freed; len(got) != 0 {
		t.Fatalf("the loading model was freed: %v", got)
	}
	end()
	h.mu.Lock()
	needs := len(h.needs["chat"])
	h.mu.Unlock()
	if needs != 0 || !chat.Alive() {
		t.Fatalf("after its call: needs %d, alive %t", needs, chat.Alive())
	}
}
