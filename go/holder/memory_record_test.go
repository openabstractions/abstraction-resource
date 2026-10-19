package holder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	res "github.com/openabstractions/abstraction-resource/go/client"
	"github.com/openabstractions/abstraction-resource/go/instrument"
	"github.com/openabstractions/abstraction-resource/go/service"
)

var memoryEndpointSequence atomic.Uint64

// The person's Memory record (resource RES-L10), written as log records by a
// served lease book that a provider's holder reaches through the resource client, as an
// installed provider does. The holder labels its lease as Options.Label says
// and again through Label; a yield the instrument confirms is one freed
// record naming the holder's lease, its label and the asker's new lease; an
// acquire that ends insufficient while memory no lease covers stands is one
// foreign record naming the largest such program.
func TestTheMemoryRecordFollowsLabelsYieldsAndForeignMemory(t *testing.T) {
	const gib = int64(1) << 30
	in := instrument.NewFixed()
	var mu sync.Mutex
	samples := map[int]instrument.Sample{}
	measure := func(change func()) {
		mu.Lock()
		defer mu.Unlock()
		change()
		var rows []instrument.Sample
		for _, sample := range samples {
			rows = append(rows, sample)
		}
		in.Set(instrument.Card0, instrument.FixedResource{Capacity: 48 * gib, Samples: rows})
	}
	measure(func() {})
	table := service.NewTable(in, nil, time.Nanosecond)
	var logged lockedBuffer
	permit := func(context.Context, *identity.Peer, string, string) error { return nil }
	book, err := service.OpenBook(service.BookOptions{Table: table, Log: slog.New(slog.NewJSONHandler(&logged, nil)),
		Hold: permit, Settle: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	leases := servedBook(t, table, book, permit)

	h, err := New(Options{Leases: leases, Resource: instrument.Card0, Idle: time.Hour, Wait: 10 * time.Second,
		Label: func(name string) string { return name }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Run(ctx)
	engine := &stoppingOwned{stopped: func() { measure(func() { delete(samples, 9) }) }}
	err = h.Ensure(context.Background(), "flux-schnell", func() (Component, error) {
		return Component{Amount: 20 * gib, Start: func(context.Context) (Owned, error) {
			measure(func() { samples[9] = instrument.Sample{PID: 9, Program: `C:\oa\engine.exe`, Amount: 20 * gib} })
			return engine, nil
		}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	held, _ := h.Snapshot("flux-schnell")
	h.Label("flux-schnell", "Krita: flux-schnell")

	asker := service.Subject{Program: `C:\Program Files\Krita\krita.exe`, Account: "S-1-5-21-7-1001"}
	got := book.Acquire(context.Background(), asker, &identity.Peer{}, instrument.Card0, 20*gib, 20000)
	if got.Lease == nil {
		t.Fatalf("the asker read %s, asked %+v", got.Outcome, got.Asked)
	}
	measure(func() {
		samples[7] = instrument.Sample{PID: 7, Program: `C:\Programs\Ollama\ollama.exe`, Amount: 30 * gib}
	})
	other := service.Subject{Program: `C:\Program Files\Blender\blender.exe`, Account: "S-1-5-21-7-1001"}
	if out := book.Acquire(context.Background(), other, &identity.Peer{}, instrument.Card0, 30*gib, 0); out.Outcome != res.AcquireOutcomeInsufficient {
		t.Fatalf("the blocked acquire read %s", out.Outcome)
	}

	var labels []string
	var freed, foreign map[string]string
	for _, line := range bytes.Split(bytes.TrimSpace(logged.Bytes()), []byte("\n")) {
		var record map[string]string
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		switch record["oa_event"] {
		case "resource.label":
			if record["lease.private"] != held || record["holder.private"] == "" {
				t.Fatalf("label record %s", line)
			}
			labels = append(labels, record["label.private"])
		case "resource.freed":
			freed = record
		case "resource.foreign":
			foreign = record
		}
	}
	if fmt.Sprint(labels) != "[flux-schnell Krita: flux-schnell]" {
		t.Fatalf("labels %q", labels)
	}
	if freed == nil || freed["lease.private"] != held || freed["label.private"] != "Krita: flux-schnell" || freed["asker.private"] != asker.Program ||
		freed["asker_lease.private"] != got.Lease.ID || freed["resource"] != instrument.Card0 || freed["amount.private"] != fmt.Sprint(20*gib) {
		t.Fatalf("freed record %v", freed)
	}
	if foreign == nil || foreign["asker.private"] != other.Program || foreign["holder.private"] != `C:\Programs\Ollama\ollama.exe` ||
		foreign["resource"] != instrument.Card0 || foreign["amount.private"] != fmt.Sprint(30*gib) {
		t.Fatalf("foreign record %v", foreign)
	}
}

// lockedBuffer is a log the served book writes from its own goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	out bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.out.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.out.Bytes()...)
}

// stoppingOwned is a component whose stop takes its bytes off the instrument.
type stoppingOwned struct {
	mu      sync.Mutex
	gone    bool
	stopped func()
}

func (o *stoppingOwned) PID() int                    { return 0 }
func (o *stoppingOwned) Ready(context.Context) error { return nil }
func (o *stoppingOwned) Alive() bool                 { o.mu.Lock(); defer o.mu.Unlock(); return !o.gone }
func (o *stoppingOwned) Stop() bool {
	o.mu.Lock()
	o.gone = true
	o.mu.Unlock()
	o.stopped()
	return true
}

func servedBook(t *testing.T, table *service.Table, book *service.Book, permit service.Policy) *res.Client {
	t.Helper()
	endpoint := listen.Endpoint(fmt.Sprintf("holder-memory-test-%d-%d", os.Getpid(), memoryEndpointSequence.Add(1)))
	if err := listen.CanEver(endpoint, service.Bound); err != nil {
		t.Skip("this platform cannot bind callers here: ", err)
	}
	host, err := service.Listen(endpoint, table)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.EnablePolicy(permit); err != nil {
		t.Fatal(err)
	}
	if err := host.EnableLeases(book); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- host.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		host.Close()
		<-done
	})
	return res.NewWithTransport(listen.FrameClient{Endpoint: endpoint})
}
