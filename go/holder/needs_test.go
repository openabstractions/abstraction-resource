package holder

import (
	"context"
	"sync"
	"testing"
	"time"

	res "github.com/openabstractions/abstraction-resource/go/client"
)

// measuredLeases grants what is asked and measures each lease's process at
// use bytes, as the table credits a bound child to its lease (RES-T1).
type measuredLeases struct {
	testLeases
	use     int64
	amounts []int64
}

func (m *measuredLeases) Acquire(resource string, amount int64, wait time.Duration) (res.AcquireResult, error) {
	m.mu.Lock()
	m.amounts = append(m.amounts, amount)
	m.mu.Unlock()
	return m.testLeases.Acquire(resource, amount, wait)
}

func (m *measuredLeases) Holders(string, bool) (res.ResourceState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var rows []res.Holder
	for _, id := range m.acquired {
		rows = append(rows, res.Holder{Evidence: res.EvidenceClaimed, Lease: id, Amount: 88 << 20},
			res.Holder{Evidence: res.EvidenceVerified, Lease: id, Program: `C:\engine.exe`, Amount: m.use})
	}
	return res.ResourceState{Holders: rows}, nil
}

type recordedNeeds struct {
	mu       sync.Mutex
	bytes    map[string]int64
	measured chan struct{}
}

func (n *recordedNeeds) Need(name string) int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.bytes[name]
}

func (n *recordedNeeds) Measured(name string, bytes int64) {
	n.mu.Lock()
	n.bytes[name] = bytes
	n.mu.Unlock()
	n.measured <- struct{}{}
}

// RES-L9: a load leases what it uses. An engine package that states its
// weights alone (88 MB) and measures 530 MB once ready leases 530 MB on its
// next load.
func TestALoadLeasesTheNeedMeasuredAtTheLastLoad(t *testing.T) {
	leases := &measuredLeases{use: 530 << 20}
	needs := &recordedNeeds{bytes: map[string]int64{}, measured: make(chan struct{}, 1)}
	h, err := New(Options{Leases: leases, Resource: "card:0", Idle: time.Hour, Needs: needs})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	load := func() func() (Component, error) {
		owned := &testOwned{alive: true, stop: true}
		return func() (Component, error) {
			return Component{Amount: 88 << 20, Start: func(context.Context) (Owned, error) { return owned, nil }}, nil
		}
	}
	if err := h.Ensure(context.Background(), "llama", load()); err != nil {
		t.Fatal(err)
	}
	// The test's own deadline bounds the measurement.
	<-needs.measured
	if !h.Unload("llama", "test") {
		t.Fatal("unload")
	}
	if err := h.Ensure(context.Background(), "llama", load()); err != nil {
		t.Fatal(err)
	}
	leases.mu.Lock()
	defer leases.mu.Unlock()
	if len(leases.amounts) != 2 || leases.amounts[0] != 88<<20 || leases.amounts[1] != 530<<20 {
		t.Fatalf("leased %v bytes; want the stated 88 MiB, then the measured 530 MiB", leases.amounts)
	}
}
