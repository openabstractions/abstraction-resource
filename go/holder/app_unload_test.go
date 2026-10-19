package holder

import (
	"context"
	"sync/atomic"
	"testing"

	res "github.com/openabstractions/abstraction-resource/go/client"
)

// An app's unload holds back no call on any holder, KeepLoaded or not:
// a new call passes at once while a call runs.
func TestAppUnloadHoldsBackNoCallWithoutKeepLoaded(t *testing.T) {
	var inFlight atomic.Int32
	// polled tells the test that the holder asked for the calls in flight.
	polled := make(chan struct{}, 1)
	h, err := New(Options{Leases: &testLeases{}, Resource: "card:0", YieldWait: testYieldWait,
		InFlight: func(string) int {
			select {
			case polled <- struct{}{}:
			default:
			}
			return int(inFlight.Load())
		}})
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
	for len(polled) > 0 {
		<-polled
	}
	go h.Yield(res.YieldRequest{Resource: "card:0", Lease: lease, Amount: 4096, Reason: res.UnloadReason(false, `C:\agents\agent.exe`)})
	// The unload has reached its wait loop once it asks for the calls in flight.
	select {
	case <-polled:
	case <-t.Context().Done():
		t.Fatal("the unload never asked for the calls in flight")
	}
	// The new call counts in InFlight from before Pass.
	inFlight.Store(2)
	ctx, cancel := context.WithTimeout(t.Context(), eventWait(t))
	defer cancel()
	if err := h.Pass(ctx, "chat"); err != nil {
		t.Fatalf("an app's unload held back a new call: %v", err)
	}
	inFlight.Store(0)
}
