package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// recordedLog is a logger whose records a test reads back, one attribute map
// per record with "msg" and "level" beside the record's attributes.
type recordedLog struct {
	mu  sync.Mutex
	out bytes.Buffer
}

func (l *recordedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.Write(p)
}

func (l *recordedLog) logger() *slog.Logger { return slog.New(slog.NewJSONHandler(l, nil)) }

func (l *recordedLog) records(t *testing.T) []map[string]string {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]string
	for _, line := range bytes.Split(bytes.TrimSpace(l.out.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record map[string]string
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("record %s: %v", line, err)
		}
		out = append(out, record)
	}
	return out
}

// Each event is one INFO record: a fixed message, oa_event, resource and
// took_ms, and each non-empty fact as a private value, amount always. The
// programs, leases, labels and amounts reach only the runtime and the
// person's own log viewer (RES-L10, logging LOG-P12).
func TestARecordCarriesItsEventAndFields(t *testing.T) {
	log := &recordedLog{}
	book := cardBook(t, card(120*gib), BookOptions{Log: log.logger()})
	book.record(auditRecord{Event: "freed", Holder: `C:\oa\engine.exe`, Lease: "card-1", Label: "Krita: flux",
		Asker: `C:\Krita\krita.exe`, AskerLease: "card-2", Resource: "card:0", Amount: 20 * gib})
	records := log.records(t)
	if len(records) != 1 {
		t.Fatalf("records %v", records)
	}
	want := map[string]string{"level": "INFO", "msg": "Memory freed for another load", "oa_event": "resource.freed",
		"holder.private": `C:\oa\engine.exe`, "lease.private": "card-1", "label.private": "Krita: flux", "asker.private": `C:\Krita\krita.exe`,
		"asker_lease.private": "card-2", "resource": "card:0", "amount.private": "21474836480", "took_ms": "0"}
	for key, value := range want {
		if records[0][key] != value {
			t.Errorf("%s = %q, want %q", key, records[0][key], value)
		}
	}
	if _, ok := records[0]["answer.private"]; ok {
		t.Errorf("an empty field is written: %v", records[0])
	}
	for _, key := range []string{"holder", "lease", "label", "asker", "asker_lease", "amount", "answer", "requested"} {
		if _, ok := records[0][key]; ok {
			t.Errorf("%s is written as a value every log reader reads: %v", key, records[0])
		}
	}
}

type heldLeaseLog struct {
	slog.Handler
	armed   atomic.Bool
	entered chan struct{}
	resume  <-chan struct{}
	stop    <-chan struct{}
}

func (l *heldLeaseLog) Handle(ctx context.Context, record slog.Record) error {
	if l.armed.CompareAndSwap(true, false) {
		close(l.entered)
		select {
		case <-l.resume:
		case <-l.stop:
		}
	}
	return l.Handler.Handle(ctx, record)
}

func TestLeaseRecordsDoNotDelayCheckedRefusalsOrExpiry(t *testing.T) {
	resume := make(chan struct{})
	log := &recordedLog{}
	writer := &heldLeaseLog{Handler: log.logger().Handler(), entered: make(chan struct{}), resume: resume, stop: t.Context().Done()}
	clock := &settableClock{now: time.Now().UTC()}
	firstTime := clock.read()
	second := Subject{Program: `C:\fixture-expiry.exe`, Account: restoredWakeOwner.Account}
	var refuse atomic.Bool
	var readyOnce sync.Once
	ready := make(chan struct{})
	var system platformWake
	book := cardBook(t, card(120*gib), BookOptions{Now: clock.read, Log: slog.New(writer), KeepSystemAwake: system.keep,
		Standing: func(_ context.Context, who Subject, _, _ string) error {
			readyOnce.Do(func() { close(ready) })
			if refuse.Load() && who == restoredWakeOwner {
				return errors.New("fixture refused standing")
			}
			return nil
		},
	})
	revoked := acquireSavedWake(t, book, restoredWakeOwner)
	expired := acquireSavedWake(t, book, second)
	host := newRestoredWakeHost(t, book)
	stopping := make(chan struct{})
	host.OnStopped = func() { close(stopping) }
	served := make(chan error, 1)
	go func() { served <- host.Serve(t.Context()) }()
	receiveRestoredWake(t, ready)
	writer.armed.Store(true)
	refuse.Store(true)
	checked := make(chan error, 1)
	go func() { checked <- book.RecheckChecked(t.Context()) }()
	receiveRestoredWake(t, writer.entered)
	if err := receiveRestoredWake(t, checked); err != nil {
		t.Fatal(err)
	}
	if rows := book.Leases(); len(rows) != 1 || rows[0].ID != expired {
		t.Fatalf("held log changed the checked refusal: %+v", rows)
	}
	clock.set(firstTime.Add(2 * DefaultLifetime))
	expiryReturned := make(chan struct{})
	go func() { book.Expire(); close(expiryReturned) }()
	receiveRestoredWake(t, expiryReturned)
	awaitFixtureWake(t, book)
	if took, released := system.counts(); took != 1 || released != 1 {
		t.Fatalf("held log changed wake teardown: took %d, released %d", took, released)
	}
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
	receiveRestoredWake(t, stopping)
	select {
	case err := <-served:
		t.Fatalf("Serve returned before the record writer: %v", err)
	default:
	}
	close(resume)
	if err := receiveRestoredWake(t, served); err != nil {
		t.Fatal(err)
	}
	records := log.records(t)
	if len(records) != 4 {
		t.Fatalf("lease records: %+v", records)
	}
	for i, want := range []struct{ id, reason string }{{revoked, "revoked"}, {expired, "expired"}} {
		r := records[i+2]
		if r["lease.private"] != want.id || r["answer.private"] != want.reason || r["oa_event"] != "resource.released" {
			t.Fatalf("ended record %d: %+v", i, r)
		}
	}
}
