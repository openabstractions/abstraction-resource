package instrument_test

import (
	"context"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
	"github.com/openabstractions/abstraction-resource/go/service"
)

const gib = int64(1) << 30

// recordedBook is the lease book over the Windows instrument reading a
// recorded card:0, with gates that permit.
func recordedBook(t *testing.T, name string) (*service.Table, *service.Book) {
	t.Helper()
	instrument.UseRecordedCard(t, name)
	table := service.NewTable(instrument.GPUCounters(), nil, time.Nanosecond)
	book, err := service.OpenBook(service.BookOptions{Table: table,
		Hold:     func(context.Context, *identity.Peer, string, string) error { return nil },
		Yield:    func(context.Context, string) error { return nil },
		Standing: func(context.Context, service.Subject, string, string) error { return nil },
		Settle:   50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return table, book
}

func asker() service.Subject {
	return service.Subject{Program: `C:\comfy\python.exe`, Account: "S-1-5-21-7-1001"}
}

// The scheduler admits against a discrete card's dedicated memory: a 24 GiB
// card in a 64 GiB machine has a 24 GiB pool, a 30 GiB request is
// insufficient before anyone is asked, and with an engine holding 18 GiB a
// 4 GiB request is granted (GPU-MEMORY-DEDICATED).
func TestSchedulerUsesDiscreteCardsDedicatedMemory(t *testing.T) {
	table, book := recordedBook(t, "discrete-24")
	if pool := table.Pool(instrument.Card0); pool != 24*gib {
		t.Fatalf("card:0 pool %.1f GiB, want 24", float64(pool)/float64(gib))
	}
	ctx := context.Background()
	if got := book.AcquireFree(ctx, asker(), &identity.Peer{}, instrument.Card0, 30*gib); got.Outcome != wire.AcquireFreeOutcomeInsufficient {
		t.Fatalf("30 GiB on a 24 GiB card read %s", got.Outcome)
	}
	if got := book.AcquireFree(ctx, asker(), &identity.Peer{}, instrument.Card0, 8*gib); got.Outcome != wire.AcquireFreeOutcomeHeld {
		t.Fatalf("8 GiB with 6 GiB free read %s", got.Outcome)
	}
	if got := book.AcquireFree(ctx, asker(), &identity.Peer{}, instrument.Card0, 4*gib); got.Outcome != wire.AcquireFreeOutcomeAcquired {
		t.Fatalf("4 GiB with 6 GiB free read %s", got.Outcome)
	}
}

// The owner's integrated Radeon 8060S keeps its pool: everything the adapter
// maps, shared with the machine's memory.
func TestSchedulerKeepsIntegratedAdaptersSharedPool(t *testing.T) {
	table, book := recordedBook(t, "radeon-8060s")
	if pool := table.Pool(instrument.Card0); pool != 4_108_677_120+106_213_045_043 {
		t.Fatalf("card:0 pool %d", pool)
	}
	if got := book.AcquireFree(context.Background(), asker(), &identity.Peer{}, instrument.Card0, 30*gib); got.Outcome != wire.AcquireFreeOutcomeAcquired {
		t.Fatalf("30 GiB on the integrated adapter read %s", got.Outcome)
	}
}
