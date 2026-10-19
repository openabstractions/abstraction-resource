package holder

import (
	"context"
	"testing"
)

// A low-memory notice that arrives while a call runs frees nothing then.
// The notice is edge-triggered (the watcher waits for plentiful memory
// before the next), so the resident must go once the call ends; otherwise
// memory stays short with the model loaded.
func TestReviewMemoryNoticeDuringACallFreesAfterIt(t *testing.T) {
	h, err := New(Options{Leases: &testLeases{}, Resource: "card:0", KeepLoaded: true})
	if err != nil {
		t.Fatal(err)
	}
	owned := &testOwned{alive: true, stop: true}
	end, err := h.Begin(context.Background(), "chat")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Ensure(context.Background(), "chat", prepare(owned)); err != nil {
		t.Fatal(err)
	}
	if got := h.YieldIdle("memory pressure"); len(got) != 0 {
		t.Fatalf("a busy resident was taken: %v", got)
	}
	end()
	if owned.Alive() {
		t.Fatal("the call ended under a standing low-memory notice and the resident stays loaded")
	}
}
