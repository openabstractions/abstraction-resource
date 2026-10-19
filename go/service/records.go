package service

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
)

// An auditRecord is one arbitration event: an ask, a yield, a refusal, or the
// lease that followed. Every ask carries who asked, who was asked, the
// resource, the bytes and the time it took. The book
// writes each one as an INFO log record of its own program.
//
// Amount is what the ask actually freed, which the instrument measured;
// Requested is what the holder had been granted or what the asker asked for.
// A record with an empty Holder is about the asker alone.
//
// Four events are the person's Memory record: label
// (a holder named what its lease holds), freed (a yield the instrument
// confirmed, written when the Acquire that caused it ends, with the lease the
// asker got in AskerLease) and foreign (an Acquire that ended insufficient or
// holders_refused while the largest memory no lease covers was Holder's)
// and unloaded (a yield to an explicit unload the instrument confirmed,
// with the unload's cause word in Cause).
type auditRecord struct {
	Event      string
	Asker      string
	AskerLease string
	Holder     string
	Lease      string
	Label      string
	Resource   string
	Amount     int64
	Requested  int64
	Answer     string
	Cause      string
	TookMS     int64
}

// recordEventPrefix starts each record's oa_event attribute, as in
// "resource.freed".
const recordEventPrefix = "resource."

// recordMessages is each event's fixed message. The record's attributes carry
// the facts.
var recordMessages = map[string]string{
	"ask":             "Asked a holder to yield",
	"acquired":        "Lease granted",
	"released":        "Lease ended",
	"refused":         "Lease call refused",
	"refusal":         "Holder refused to yield",
	"label":           "Lease labelled",
	"bound":           "Lease bound to a process",
	"freed":           "Memory freed for another load",
	"foreign":         "Load blocked by memory OpenAbstractions doesn't manage",
	"unloaded":        "Memory freed on request",
	"borrower":        "Lease group changed",
	"yield_borrowers": "Asked a lease group to yield",
}

// privateSuffix marks an attribute that names a program or what it holds.
// Another program's holdings are what abstraction.resource/table.read guards,
// so these values reach only the record's emitter and the person's
// own log viewer. Every other reader of the runtime's log
// receives oa_event, resource and took_ms.
const privateSuffix = ".private"

// LeaseAttribute and AskerLeaseAttribute name a record's lease and the
// asking lease in its private attributes, the keys the person's log viewer
// reads them by.
const (
	LeaseAttribute      = "lease" + privateSuffix
	AskerLeaseAttribute = "asker_lease" + privateSuffix
)

// attrs are the record's attributes: oa_event, resource and took_ms, and
// each non-empty fact of the event as a private value, amount always.
func (r auditRecord) attrs() []slog.Attr {
	out := []slog.Attr{slog.String("oa_event", recordEventPrefix+r.Event)}
	if r.Resource != "" {
		out = append(out, slog.String("resource", r.Resource))
	}
	if r.Cause != "" {
		out = append(out, slog.String("cause", r.Cause))
	}
	for _, field := range [...]struct{ key, value string }{
		{"asker" + privateSuffix, r.Asker}, {AskerLeaseAttribute, r.AskerLease}, {"holder" + privateSuffix, r.Holder},
		{LeaseAttribute, r.Lease}, {"label" + privateSuffix, r.Label}, {"answer" + privateSuffix, r.Answer},
	} {
		if field.value != "" {
			out = append(out, slog.String(field.key, field.value))
		}
	}
	out = append(out, slog.String("amount"+privateSuffix, strconv.FormatInt(r.Amount, 10)))
	if r.Requested != 0 {
		out = append(out, slog.String("requested"+privateSuffix, strconv.FormatInt(r.Requested, 10)))
	}
	return append(out, slog.String("took_ms", strconv.FormatInt(r.TookMS, 10)))
}

type queuedLeaseRecord struct {
	record slog.Record
	tried  chan struct{}
	after  func()
}

type leaseRecordQueue struct {
	mu      sync.Mutex
	pending []queuedLeaseRecord
	idle    chan struct{}
}

// record waits for this call's INFO record to be tried. Queue the events
// owned by a lease check or expiry under the Book lock before returning.
func (b *Book) record(r auditRecord) {
	waitLeaseRecord(true, b.queueRecord(r))
}

func waitLeaseRecord(wait bool, tried <-chan struct{}) {
	if wait && tried != nil {
		<-tried
	}
}

func (b *Book) queueRecord(r auditRecord) <-chan struct{} {
	return b.queueRecordAfter(r, nil)
}

func (b *Book) queueRecordAfter(r auditRecord, after func()) <-chan struct{} {
	if b.log == nil {
		return nil
	}
	message := recordMessages[r.Event]
	if message == "" {
		message = "Lease event"
	}
	out := slog.NewRecord(b.now(), slog.LevelInfo, message, 0)
	out.AddAttrs(r.attrs()...)
	return b.queueLeaseLog(out, after)
}

func (b *Book) queueLeaseLog(out slog.Record, after func()) <-chan struct{} {
	item := queuedLeaseRecord{record: out, tried: make(chan struct{}), after: after}
	q := &b.records
	q.mu.Lock()
	q.pending = append(q.pending, item)
	if q.idle == nil {
		q.idle = make(chan struct{})
		go q.write(b.log.Handler())
	}
	q.mu.Unlock()
	return item.tried
}

func (q *leaseRecordQueue) write(handler slog.Handler) {
	ctx := context.Background()
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			close(q.idle)
			q.idle = nil
			q.pending = nil
			q.mu.Unlock()
			return
		}
		item := q.pending[0]
		q.pending[0] = queuedLeaseRecord{}
		q.pending = q.pending[1:]
		q.mu.Unlock()
		if handler.Enabled(ctx, item.record.Level) {
			//unchecked: the handler owns delivery errors; a record is tried once
			handler.Handle(ctx, item.record)
		}
		if item.after != nil {
			item.after()
		}
		close(item.tried)
	}
}

func (q *leaseRecordQueue) draining() <-chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.idle
}

// The caller holds Book.mu. During the final join the calling owner waits
// for its own records, including after the Host gives up the Book.
func (b *Book) waitsForLeaseRecords() bool {
	return b.wakeHost == nil || b.wakeStopped
}

// leaseCheckReports owns the Host's startup and expiry errors. The next
// report keeps its first error and the number of further errors it covers.
type leaseCheckReports struct {
	mu      sync.Mutex
	pending error
	more    int
	idle    chan struct{}
}

func (q *leaseCheckReports) add(report func(error), err error) {
	if report == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending != nil {
		q.more++
		return
	}
	q.pending = err
	if q.idle == nil {
		q.idle = make(chan struct{})
		go q.write(report)
	}
}

func (q *leaseCheckReports) write(report func(error)) {
	for {
		q.mu.Lock()
		err, more := q.pending, q.more
		if err == nil {
			close(q.idle)
			q.idle = nil
			q.mu.Unlock()
			return
		}
		q.pending, q.more = nil, 0
		q.mu.Unlock()
		if more != 0 {
			err = fmt.Errorf("%w (%d more lease check errors)", err, more)
		}
		report(err)
	}
}

func (q *leaseCheckReports) wait() {
	q.mu.Lock()
	idle := q.idle
	q.mu.Unlock()
	if idle != nil {
		<-idle
	}
}
