package service

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/fileid"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
	"github.com/openabstractions/abstraction-rights/go/authorization/gate"
	watch "github.com/openabstractions/abstraction-watch/go"
)

// The rights rules of abstraction.resource/leases@1.
//
// ActionHold is decided for the asking program on the resource it asks for,
// before the table is read (CONTRACT.md RES-L1). ResourceAwake is the wake
// hold's resource, and AwakeRight is the word rights carried for it before the
// hold became a lease: both name this one decision (RES-A1).
//
// ActionYield is decided for the service's own program on a lease holder's
// program, the subject the lease names: the person's switch for whether that
// app's leases may be asked back (RES-L3). Only an evaluated deny keeps the
// app's memory; no rule asks it as before.
const (
	ActionHold    = "abstraction.resource/hold"
	ActionYield   = "abstraction.resource/yield"
	ResourceAwake = "awake"
	AwakeRight    = "awake"
)

// The answers a YieldRecord carries. A refusal appends ": " and its reason.
const (
	AnswerYielded    = "yielded"
	AnswerRefused    = "refused"
	AnswerUnanswered = "unanswered"
)

// reasonBusyRequest is the reason word of a holder that refuses a yield
// while a request still uses its component (RES-L3). legacyBusyReason is the
// sentence holders built before 2026-11-26 answer for the same refusal. The
// book records it as the word, and an asker reads one word from every holder.
const (
	reasonBusyRequest = "busy:request"
	legacyBusyReason  = "component has an active request"
)

// MaxAcquireWait and MaxObserveWait are the contract's bounds on wait_ms.
const (
	MaxAcquireWait = 120000 * time.Millisecond
	MaxObserveWait = 30000 * time.Millisecond
)

// DefaultLifetime is how long a lease stands without a renewal (RES-L4). It is
// four times the slowest unload
// research/resources/MEASUREMENT-2026-09-22.md timed, so a holder that has
// just been granted bytes has time to occupy them before it must say it is
// still there.
const DefaultLifetime = 30 * time.Second

// DefaultSettle is how long the service waits for a holder's bytes to leave
// the instrument after it answered yielded. Both unloads measured on
// 2026-09-22 froze on Windows' counters within one poll of the engine's
// answer, 7.7-7.9 s; twice that is a bound a slower model still fits inside.
const DefaultSettle = 16 * time.Second

// settlePoll is how often the instrument is re-read while bytes are leaving.
const settlePoll = 300 * time.Millisecond

// A Subject is a holder as rights names it: an absolute image path or a
// package family, and a Windows SID or a POSIX uid.
type Subject struct {
	Program string
	Account string
}

func (s Subject) same(other Subject) bool {
	return s.Program == other.Program && s.Account == other.Account
}

// A HolderPolicy decides whether the leases of one holder program, an
// absolute image path or a package family as the lease names it, may be
// asked back (RES-L3). It returns an error only for the person's evaluated
// deny; wrap ErrPolicyUnavailable when no decision could be obtained, which
// asks the holder as no rule does.
type HolderPolicy func(ctx context.Context, program string) error

// A record is one live lease.
type record struct {
	ID       string    `json:"id"`
	Resource string    `json:"resource"`
	Amount   int64     `json:"amount"`
	Program  string    `json:"program"`
	Account  string    `json:"account,omitempty"`
	Grant    string    `json:"grant,omitempty"`
	Detail   string    `json:"detail,omitempty"`
	Since    time.Time `json:"since"`
	RenewBy  time.Time `json:"renew_by"`
	// A verified child may spend this lease's reservation. The start identity
	// prevents a later process reusing its PID from inheriting the credit.
	ProcessPID   int    `json:"process_pid,omitempty"`
	ProcessStart string `json:"process_start,omitempty"`
	// HolderPID and HolderStart are the holder's own process, which bound
	// the lease to itself (BindProcess with its own PID): the lease lives as
	// long as that process. They credit the lease with no usage.
	HolderPID   int    `json:"holder_pid,omitempty"`
	HolderStart string `json:"holder_start,omitempty"`
	// watched marks a bound lease whose lifetime is its bound process: the
	// book waits on that process's exit through a kernel handle and ends
	// the lease then (RES-L4). Its renew_by is written once, far out, and
	// never moves.
	watched bool
	// Label is the holder's own words for what the lease holds, as
	// app: model (Label). Display only; it carries no authority.
	Label string `json:"label,omitempty"`
	// Borrowers are the leases of this holding's group, in the order they
	// were added: leases that use memory this lease holds (RES-L11). A
	// member leaves when its lease ends; the group ends with this lease.
	Borrowers []string `json:"borrowers,omitempty"`
	// held marks a lease whose lifetime is its holder's connection rather
	// than renew_by: the wake hold, which the rights service keeps on the
	// holder's own connection and ends when that holder closes, exits or is
	// killed (CONTRACT.md RES-A1). Such a lease never expires on a clock and
	// is never written to the book, because the connection that owned it did
	// not survive the restart either.
	held       bool
	recordOnly bool
	controller *leaseController
	// restored leases keep their reservations while they wait for Standing.
	restored bool
}

// leaseController is receiving-side evidence for one delegated acquisition.
// It is process-local and is never serialized with the original owner's lease.
type leaseController struct {
	who     Subject
	process identity.Process
}

func (r *record) subject() Subject { return Subject{Program: r.Program, Account: r.Account} }

func (r *record) lease() wire.Lease {
	return wire.Lease{ID: r.ID, Resource: r.Resource, Amount: r.Amount,
		Since: stamp(r.Since), RenewBy: stamp(r.RenewBy)}
}

// A question is one yield request put to a holder that implements the
// contract and not yet answered.
type question struct {
	request wire.YieldRequest
	holder  Subject
	lease   string
	seq     uint64
	done    chan struct{}
	answer  wire.YieldAnswer
	reason  string
	before  int64
	// notice marks a request for a lease the service already ended. No
	// asker waits on it; the holder's answer removes it.
	notice bool
	// delivered marks a request the holder's Observe has returned: the
	// holder is observing, so its silence is not a missed renewal.
	delivered bool
	host      *Host
	ended     bool
}

// persisted is the lease book on disk.
type persisted struct {
	Profile string    `json:"profile"`
	Leases  []*record `json:"leases"`
}

const leaseProfile = "abstraction.resource/leases@1"

// maxBook bounds the persisted book. A lease is a few hundred bytes; a machine
// with more leases than this fits has a different problem than arbitration.
const maxBook = 1 << 20

// A Book is the lease record of abstraction.resource/leases@1: who holds a
// grant of a resource, who was asked to give bytes back, and what they
// answered. It measures nothing itself — the table's instrument does — and it
// kills nothing (RES-L5).
type Book struct {
	table    *Table
	log      *slog.Logger
	path     string
	now      func() time.Time
	lifetime time.Duration
	settle   time.Duration
	inspect  func(int) (instrument.ProcessInfo, error)
	// watches holds each watched lease's exit source (WATCH-E1), under mu.
	watches map[string]*watch.ExitSource
	// child measures a bound child through a handle on that process where
	// the instrument's samples carry no process identity (RES-L2); nil
	// where the instrument has no such measurement.
	child           func(pid int, startID string) (int64, error)
	keepAwake       func(why string) (func(), error)
	keepSystemAwake func(why string) (func(), error)
	wake            wakeWork
	saves           leaseSaveWork
	// The serving Host owns both platform requests. A Book used on its own
	// can still request wake for new leases and connection holds.
	wakeHost        *Host
	wakeStopped     bool
	records         leaseRecordQueue
	borrowerBatches int
	borrowersIdle   chan struct{}

	hold     Policy
	yield    HolderPolicy
	standing SubjectPolicy

	mu             sync.Mutex
	leases         map[string]*record
	removals       map[string]chan struct{} // Active removal by exact resource, under mu.
	leaseCheck     uint64                   // Raised with each Standing check snapshot, under mu.
	waiting        map[uint64]*question
	observe        *watch.Gate
	pending        map[pendingKey]*pendingAcquire
	pendingObserve *watch.Gate
	// shortenedRestoredDeadlines is consumed by the first Host under mu.
	shortenedRestoredDeadlines bool
	// words is each waiting asker's waiting word, by asker and pool, with
	// the count of its Acquires still in their ask loop (RES-L8).
	words map[string]*waitingWord
	// asking counts, per pool and under mu, the plain Acquire calls in
	// their ask loop. AcquireFree reads held while any is: bytes their
	// yields free are theirs (RES-L6).
	asking map[string]int
	seq    uint64
	epoch  string
	// renewed wakes followExpiry after every change to the leases, so it
	// arms its timer for the earliest renew_by again.
	renewed chan struct{}
	// afterFirstTry runs in Acquire once its first grant decision has
	// failed and before it asks anybody. Tests use it to act inside that
	// window; nil in every shipped composition.
	afterFirstTry func()
}

// BookOptions configures a Book. Table is required.
type BookOptions struct {
	Table *Table
	// Log receives every ask, yield and refusal as one INFO record of the
	// book's program (RES-L10). Nil records nothing. A serving Host joins
	// pending writes at stop. Lease checks, expiry, Release, refused Renew and
	// refusing Answer can return while their records are still waiting.
	Log *slog.Logger
	// Path is the file the leases live in, so a restart keeps them. An empty
	// path keeps them in memory only.
	Path string
	// Hold decides ActionHold for the asking caller. Without it every
	// acquire reads unavailable (RES-L1). One acquire may repeat the same
	// decision after a lease check or removal. Hold must not ask the person.
	Hold Policy
	// Yield decides ActionYield for the service's own program on a lease
	// holder's program, the person's switch for that app's leases (RES-L3).
	// Nil asks every holder.
	Yield HolderPolicy
	// Lifetime is how long a lease stands without a renewal; zero is
	// DefaultLifetime. Settle is how long bytes have to leave the instrument
	// after a holder answered yielded; zero is DefaultSettle.
	Lifetime time.Duration
	Settle   time.Duration
	// Now is the service's clock. Nil is time.Now.
	Now func() time.Time
	// InspectProcess supplies process relation evidence. Nil uses the local
	// platform inspector; injection permits deterministic refusal tests.
	InspectProcess func(int) (instrument.ProcessInfo, error)
	// ChildUsage measures one bound child's use through a handle on that
	// exact process. Nil takes the instrument's own (instrument.ChildMeasured)
	// where it has one; injection permits deterministic accounting tests.
	ChildUsage func(pid int, startID string) (int64, error)
	// KeepAwake takes the platform's wake request and returns its release.
	// The book holds one request while any lease of resource awake granted
	// through Acquire lives beside its holders card lease, and releases it
	// when the last pair ends (RES-A1). KeepSystemAwake owns non-card holds.
	KeepAwake func(why string) (release func(), err error)
	// KeepSystemAwake keeps non-card wake leases awake without requiring the display.
	KeepSystemAwake func(why string) (release func(), err error)
	// Standing decides ActionHold again for a live lease's holder, by the
	// subject the lease names, with no call in flight and asking nobody.
	// Renew asks it before it extends an acquired lease, and Recheck asks it
	// for the holder of every acquired lease and ends each lease it refuses
	// (RES-L7). Without it every decision reads unavailable: Recheck ends
	// nothing and Renew leaves renew_by unmoved, so an acquired lease ends
	// within one lifetime.
	Standing SubjectPolicy
}

// A SubjectPolicy decides one action on one resource for a subject a lease
// names. Wrap ErrPolicyUnavailable when no decision could be obtained; every
// other error is a refusal.
type SubjectPolicy func(ctx context.Context, who Subject, action, resource string) error

// OpenBook reads the leases a previous run left, drops those whose renew_by
// has passed, and answers from there on. A file that cannot be read is an
// error: an unreadable book is never an empty one.
func OpenBook(options BookOptions) (*Book, error) {
	if options.Table == nil {
		return nil, errors.New("resource leases: nil table")
	}
	if options.Hold != nil {
		// The Hold gate decides resource actions only (RIGHTS-A7).
		designated, err := gate.For(actionNamespace, options.Hold)
		if err != nil {
			return nil, fmt.Errorf("resource leases: %w", err)
		}
		options.Hold = designated
	}
	b := &Book{table: options.Table, log: options.Log,
		path: options.Path, now: options.Now, lifetime: options.Lifetime, settle: options.Settle,
		hold: options.Hold, yield: options.Yield, standing: options.Standing, inspect: options.InspectProcess, child: options.ChildUsage,
		watches:   map[string]*watch.ExitSource{},
		keepAwake: options.KeepAwake, keepSystemAwake: options.KeepSystemAwake, observe: watch.NewGate(watch.DefaultWaiters),
		pending: map[pendingKey]*pendingAcquire{}, pendingObserve: watch.NewGate(watch.DefaultWaiters),
		epoch: rand.Text(), leases: map[string]*record{}, waiting: map[uint64]*question{}, words: map[string]*waitingWord{},
		asking: map[string]int{}, renewed: make(chan struct{}, 1)}
	if b.now == nil {
		b.now = time.Now
	}
	options.Table.prepareCredit = b.prepareTableCredit
	if b.inspect == nil {
		b.inspect = instrument.InspectProcess
	}
	if measured, ok := options.Table.instrument.(instrument.ChildMeasured); ok && b.child == nil {
		b.child = measured.ChildUsage
	}
	if b.lifetime <= 0 {
		b.lifetime = DefaultLifetime
	}
	if b.settle <= 0 {
		b.settle = DefaultSettle
	}
	if b.path == "" {
		return b, nil
	}
	if !filepath.IsAbs(b.path) {
		return nil, errors.New("resource leases: absolute book path required")
	}
	if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, fmt.Errorf("resource leases: %s: %w", b.path, err)
	}
	if len(data) > maxBook {
		return nil, fmt.Errorf("resource leases: %s is larger than %d bytes", b.path, maxBook)
	}
	var book persisted
	if err := json.Unmarshal(data, &book); err != nil || book.Profile != leaseProfile {
		return nil, fmt.Errorf("resource leases: %s is not %s; repair or remove it", b.path, leaseProfile)
	}
	now := b.now()
	for _, kept := range book.Leases {
		if kept == nil || kept.ID == "" || kept.Resource == "" || !kept.RenewBy.After(now) {
			continue
		}
		deadline := now.Add(min(kept.RenewBy.Sub(now), b.lifetime))
		b.shortenedRestoredDeadlines = b.shortenedRestoredDeadlines || deadline.Before(kept.RenewBy)
		kept.RenewBy = deadline
		kept.restored = true
		b.leases[kept.ID] = kept
		if n := serial(kept.ID); n > b.seq {
			b.seq = n
		}
	}
	b.mu.Lock()
	b.restoreWatchesLocked(now)
	b.pruneGroupsLocked()
	b.mu.Unlock()
	return b, nil
}

// lastingRenewBy is the renew_by a watched lease carries: written once, far
// enough out that a reader that knows only renew_by keeps the lease, and
// never refreshed. The provider kit's holder renews no lease whose renew_by
// is this far out (holder.LastingAfter).
func lastingRenewBy(now time.Time) time.Time { return now.AddDate(100, 0, 0) }

// lifeProcess is the process whose lifetime is live's: its bound engine,
// else the holder that bound the lease to itself.
func (r *record) lifeProcess() (int, string, bool) {
	if r.ProcessPID > 0 && r.ProcessStart != "" {
		return r.ProcessPID, r.ProcessStart, true
	}
	return r.HolderPID, r.HolderStart, r.HolderPID > 0 && r.HolderStart != ""
}

// watchLocked makes live's lifetime its bound process's (RES-L4): the book
// waits on that process's exit and ends the lease then, and renew_by is
// written once, far out. The exit comes from watch.Exits (WATCH-E1) on the
// held process occurrence. An error, or a platform where Exits declares
// None, leaves the lease on its clock; instrument.ErrProcessGone is a
// process that has already exited. The caller holds mu and saves.
func (b *Book) watchLocked(live *record, now time.Time) error {
	pid, start, bound := live.lifeProcess()
	if live.watched || !bound {
		return nil
	}
	held, err := instrument.HoldProcess(pid, start)
	if err != nil {
		return err
	}
	source, err := watch.Exits(context.Background(), held)
	//unchecked: the source waits on its own duplicate; the held handle only proved the occurrence
	held.Close()
	if err != nil {
		return err
	}
	if source.Mechanism() != watch.Native {
		return errExitUnwatched
	}
	live.watched = true
	live.RenewBy = lastingRenewBy(now)
	b.watches[live.ID] = source
	go b.followProcess(live, source)
	return nil
}

// errExitUnwatched is a platform where watch.Exits has no native source.
var errExitUnwatched = errors.New("process exit is not watched on this platform")

// followProcess ends live when its bound process exits. A source that ends
// without an exit was closed because the lease ended, or failed; a failed
// source puts the still-live lease back on its clock.
func (b *Book) followProcess(live *record, source *watch.ExitSource) {
	exited := false
	select {
	case <-source.Exited():
		exited = true
	case <-source.Done():
		select {
		case <-source.Exited():
			exited = true
		default:
		}
	}
	b.mu.Lock()
	before := b.currentRevision()
	current := b.leases[live.ID] == live && b.watches[live.ID] == source
	if current && exited {
		delete(b.leases, live.ID)
	} else if current {
		live.watched = false
		live.RenewBy = b.now().Add(b.lifetime)
	}
	if current {
		b.save()
	}
	b.unlockAfterChanges(before)
	switch {
	case current && exited:
		b.record(auditRecord{Event: "released", Asker: live.Program, Lease: live.ID, Resource: live.Resource,
			Amount: live.Amount, Answer: "process exited"})
	case current:
		b.record(auditRecord{Event: "bound", Lease: live.ID, Holder: live.Program,
			Answer: oneLine("the bound process is no longer watched; the lease is on its clock: " + fmt.Sprint(source.Err()))})
	}
}

// restoreWatchesLocked watches each restored bound lease's process again. A
// lease whose process has exited ends; one whose process cannot be watched
// goes back on its clock, one lifetime from now. The caller holds mu.
func (b *Book) restoreWatchesLocked(now time.Time) {
	for id, live := range b.leases {
		if _, _, bound := live.lifeProcess(); !bound {
			continue
		}
		err := b.watchLocked(live, now)
		switch {
		case errors.Is(err, instrument.ErrProcessGone):
			delete(b.leases, id)
		case err != nil && live.RenewBy.After(now.Add(b.lifetime)):
			live.RenewBy = now.Add(b.lifetime)
		}
	}
}

// pruneWatchesLocked stops the watch of every lease that has ended. The
// caller holds mu.
func (b *Book) pruneWatchesLocked() {
	for id, source := range b.watches {
		if live := b.leases[id]; live == nil || !live.watched {
			delete(b.watches, id)
			//unchecked: a closed source has ended; its cleanup error has no lease left to report on
			source.Close()
		}
	}
}

// saveShortenedRestoredDeadlines queues a snapshot after the Host has taken
// ownership. The counted writer joins at stop. Wake still needs a check.
func (b *Book) saveShortenedRestoredDeadlines() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.shortenedRestoredDeadlines {
		b.shortenedRestoredDeadlines = false
		b.queueLeaseSnapshot()
	}
}

// syncAwake partitions wake leases between system-only holds and the
// provisional card-paired display holds. The caller holds mu.
// cardPrefix begins every card resource, card:0 first.
const cardPrefix = "card:"

func (b *Book) syncAwake() {
	b.syncAwakeAt(time.Time{})
}

func (b *Book) syncAwakeAt(now time.Time) {
	if b.wakeStopped {
		b.wantWake(0, 0)
		return
	}
	carding := map[Subject]bool{}
	for _, lease := range b.leases {
		if strings.HasPrefix(lease.Resource, cardPrefix) && !lease.held && !lease.restored && lease.RenewBy.After(now) {
			carding[lease.subject()] = true
		}
	}
	live := 0
	system := 0
	for _, lease := range b.leases {
		if lease.restored || !lease.held && !lease.RenewBy.After(now) {
			continue
		}
		if lease.Resource == ResourceAwake && !lease.held && carding[lease.subject()] {
			live++
		} else if lease.Resource == ResourceAwake && !lease.recordOnly {
			// A checked hold waiting for its own attempt cannot keep an
			// older request on. Its demand joins at system start admission.
			if hold := b.wake.holds[lease.ID]; hold == nil || hold.attempt != 0 {
				system++
			}
		}
	}
	b.wantWake(system, live)
}

// serial reads the counter out of a lease id so a restart never reissues one.
func serial(id string) uint64 {
	_, digits, found := strings.Cut(id, "-")
	if !found {
		return 0
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// Claims is the live leases as rows of the table, so a lease is visible to
// every reader of who holds the resource, the awake hold included (RES-A1).
// The row carries the lease id and the rule it sits under; its evidence is
// claimed, because a grant is what was promised and the instrument measures
// what is held.
func (b *Book) Claims() Claims {
	return func() []Claim {
		b.mu.Lock()
		defer b.unlockAfterChanges(b.currentRevision())
		b.expire(b.now())
		out := make([]Claim, 0, len(b.leases))
		for _, live := range b.leases {
			out = append(out, Claim{Resource: live.Resource, Program: live.Program, Account: live.Account,
				Grant: live.Grant, Detail: live.Detail, Since: live.Since, Lease: live.ID, Amount: live.Amount})
		}
		return out
	}
}

// Acquire is the contract's order: the rights decision, then the table, then
// the holders (CONTRACT.md RES-L1, RES-L2). Nothing is killed and nothing is
// allocated on the asker's behalf; the lease is a grant against the table.
func (b *Book) Acquire(ctx context.Context, who Subject, peer *identity.Peer, resource string, amount, waitMs int64) wire.AcquireResult {
	return b.acquire(ctx, who, resource, amount, waitMs, func() error { return b.holdDecision(ctx, peer, resource) })
}

// A freedYield is one yield the instrument confirmed during an Acquire. It
// is written as a freed record when that Acquire ends, so the record can name
// the lease the asker got.
type freedYield struct {
	holder, lease, label, resource string
	amount, took                   int64
}

// An arbitration is one Acquire's running state: the yields it confirmed and
// the person's switch for each holder program it met, decided once.
type arbitration struct {
	ctx     context.Context
	who     Subject
	freed   []freedYield
	keeps   map[string]bool
	pending *pendingAcquire
}

// keeps reports whether the person keeps live's memory from this asker. An
// asker's own leases are its own to ask back (RES-L9), so the switch never
// keeps them.
func (b *Book) keeps(run *arbitration, live *record) bool {
	if run == nil || live.subject().same(run.who) {
		return false
	}
	kept, decided := run.keeps[live.Program]
	if !decided {
		kept = b.kept(run.ctx, live.Program)
		run.keeps[live.Program] = kept
	}
	return kept
}

func (b *Book) acquire(ctx context.Context, who Subject, resource string, amount, waitMs int64, decide func() error) wire.AcquireResult {
	return b.acquireOccurrence(ctx, who, resource, amount, waitMs, decide, nil)
}

func (b *Book) acquireOccurrence(ctx context.Context, who Subject, resource string, amount, waitMs int64, decide func() error, pending *pendingAcquire) wire.AcquireResult {
	run := &arbitration{ctx: ctx, who: who, keeps: map[string]bool{}, pending: pending}
	result := b.arbitrate(ctx, who, resource, amount, waitMs, decide, run)
	b.recordEnd(who, resource, result, run)
	return result
}

// recordEnd writes what the person's Memory view reads once an Acquire ends:
// one freed record per confirmed yield, naming the lease the asker got, and,
// for an Acquire that ended insufficient or holders_refused, the largest
// memory no lease covers.
func (b *Book) recordEnd(who Subject, resource string, result wire.AcquireResult, run *arbitration) {
	askerLease := ""
	if result.Lease != nil {
		askerLease = result.Lease.ID
	}
	for _, freed := range run.freed {
		b.record(auditRecord{Event: "freed", Holder: freed.holder, Lease: freed.lease, Label: freed.label,
			Asker: who.Program, AskerLease: askerLease, Resource: freed.resource, Amount: freed.amount, TookMS: freed.took})
	}
	if result.Outcome != wire.AcquireOutcomeInsufficient && result.Outcome != wire.AcquireOutcomeHoldersRefused {
		return
	}
	if program, bytes := b.largestForeign(who, resource); program != "" {
		b.record(auditRecord{Event: "foreign", Asker: who.Program, Holder: program, Resource: resource, Amount: bytes})
	}
}

// largestForeign is the program holding the most of resource that no lease
// covers (RES-T1), other than the asker, and its bytes; "" when the table
// cannot be read or shows no such memory.
func (b *Book) largestForeign(who Subject, resource string) (program string, amount int64) {
	state, err := b.table.Holders(resource, false)
	if err != nil {
		return "", 0
	}
	by := map[string]int64{}
	for _, row := range state.Holders {
		if row.Evidence != wire.EvidenceVerified || row.Lease != "" || row.Amount <= 0 || row.Program == "" ||
			row.Program == who.Program {
			continue
		}
		by[row.Program] += row.Amount
	}
	for name, bytes := range by {
		if bytes > amount || bytes == amount && name < program {
			program, amount = name, bytes
		}
	}
	return program, amount
}

func (b *Book) arbitrate(ctx context.Context, who Subject, resource string, amount, waitMs int64, decide func() error, run *arbitration) wire.AcquireResult {
	asked := []wire.YieldRecord{}
	if ctx.Err() != nil {
		return wire.AcquireResult{Outcome: wire.AcquireOutcomeUnavailable, Asked: asked}
	}
	if resource == "" || amount < 0 || waitMs < 0 || time.Duration(waitMs)*time.Millisecond > MaxAcquireWait || who.Program == "" {
		return wire.AcquireResult{Outcome: wire.AcquireOutcomeInvalid, Asked: asked}
	}
	attempt := leaseAdmission{ctx: ctx, who: who, resource: resource, amount: amount, decide: decide}
	if result := b.acquireAttempt(&attempt, true, asked); result != nil {
		return *result
	}
	defer func() {
		b.mu.Lock()
		key := b.table.poolOf(resource)
		b.leaveWaitingLocked(who, resource)
		if b.asking[key]--; b.asking[key] <= 0 {
			delete(b.asking, key)
		}
		b.mu.Unlock()
	}()
	if b.afterFirstTry != nil {
		b.afterFirstTry()
	}
	first, permission := b.plan(&attempt, nil, nil)
	if permission != leasePermitted {
		return b.refusedAcquire(&attempt, permission, asked)
	}
	if !first.feasible {
		return b.insufficientAcquire(&attempt, first.short, asked)
	}
	kept, permission := b.plan(&attempt, run, nil)
	if permission != leasePermitted {
		return b.refusedAcquire(&attempt, permission, asked)
	}
	if kept.missing > 0 {
		return b.insufficientAcquire(&attempt, kept.missing, asked)
	}
	asked = append(asked, b.keptRecords(run, kept.kept)...)
	if !kept.feasible {
		b.record(auditRecord{Event: "refused", Asker: who.Program, Resource: resource, Amount: amount, Answer: "holders_refused"})
		return wire.AcquireResult{Outcome: wire.AcquireOutcomeHoldersRefused, Asked: asked}
	}

	deadline := b.now().Add(time.Duration(waitMs) * time.Millisecond)
	for {
		more, missing, permission := b.ask(&attempt, deadline, run)
		asked = append(asked, more...)
		if permission != leasePermitted {
			return b.refusedAcquire(&attempt, permission, asked)
		}
		if missing > 0 {
			return b.insufficientAcquire(&attempt, missing, asked)
		}
		result := b.acquireAttempt(&attempt, false, asked)
		if result != nil {
			return *result
		}
		yielded := slices.ContainsFunc(more, func(entry wire.YieldRecord) bool {
			return entry.Answer == AnswerYielded && entry.Amount > 0
		})
		if !yielded || !b.now().Before(deadline) {
			break
		}
	}
	b.record(auditRecord{Event: "refused", Asker: who.Program, Resource: resource, Amount: amount, Answer: "holders_refused"})
	return wire.AcquireResult{Outcome: wire.AcquireOutcomeHoldersRefused, Asked: asked}
}

type leasePermission uint8

const (
	leasePermitted leasePermission = iota
	leaseDenied
	leaseUnavailable
	leaseCanceled
	leaseReserved
)

// leaseAdmission owns one call's context, exact policy subject and decision.
type leaseAdmission struct {
	ctx        context.Context
	who        Subject
	resource   string
	amount     int64
	decide     func() error
	generation uint64
	decision   error
	decided    bool
	issued     bool
}

func (b *Book) leasePermission(call *leaseAdmission, wait bool) leasePermission {
	for {
		b.mu.Lock()
		generation, removed := b.leaseCheck, b.removals[call.resource]
		canceled := call.ctx.Err() != nil
		b.mu.Unlock()
		if canceled {
			return leaseCanceled
		}
		if wait && removed != nil {
			call.decided = false
			if !waitRemoval(call.ctx, removed) {
				return leaseCanceled
			}
			continue
		}
		if !call.decided || call.generation != generation {
			call.generation = generation
			call.decision = call.decide()
			call.decided = true
			continue
		}
		switch {
		case errors.Is(call.decision, ErrPolicyUnavailable):
			return leaseUnavailable
		case call.decision != nil:
			return leaseDenied
		case removed != nil:
			return leaseReserved
		default:
			return leasePermitted
		}
	}
}

// withLeaseMeasurement checks the call and its exact observation in the same
// lock as the disposition. use may inspect or change Book memory only.
func (b *Book) withLeaseMeasurement(call *leaseAdmission, wait bool, sibling string, use func(leaseMeasurement, error, time.Time)) leasePermission {
	for {
		if permission := b.leasePermission(call, wait); permission != leasePermitted {
			return permission
		}
		measurement, readErr := b.measureLease(call.resource, true, true)
		if sibling != "" {
			measurement.yieldBaseline = b.measured(sibling, "")
		}
		b.mu.Lock()
		if call.ctx.Err() != nil {
			b.mu.Unlock()
			return leaseCanceled
		}
		if call.generation != b.leaseCheck {
			b.mu.Unlock()
			continue
		}
		if b.removals[call.resource] != nil {
			call.decided = false
			b.mu.Unlock()
			if !wait {
				return leaseReserved
			}
			continue
		}
		now := b.now()
		if !measurement.basis.same(b.creditBasisLocked(call.resource, now)) {
			b.mu.Unlock()
			continue
		}
		before := b.currentRevision()
		if readErr == nil {
			b.expire(now)
		}
		if call.ctx.Err() != nil {
			b.unlockAfterChanges(before)
			return leaseCanceled
		}
		afterExpiry := b.currentRevision()
		use(measurement, readErr, now)
		b.unlockAfterSave(call.ctx, before, b.currentRevision() != afterExpiry)
		return leasePermitted
	}
}

func (b *Book) refusedAcquire(call *leaseAdmission, permission leasePermission, asked []wire.YieldRecord) wire.AcquireResult {
	outcome := wire.AcquireOutcomeUnavailable
	answer := "unavailable"
	if permission == leaseDenied {
		outcome, answer = wire.AcquireOutcomeNotPermitted, "not_permitted"
	}
	if permission == leaseDenied || permission == leaseUnavailable {
		b.record(auditRecord{Event: "refused", Asker: call.who.Program, Resource: call.resource, Amount: call.amount, Answer: answer})
	}
	return wire.AcquireResult{Outcome: outcome, Asked: asked}
}

func (b *Book) insufficientAcquire(call *leaseAdmission, missing int64, asked []wire.YieldRecord) wire.AcquireResult {
	b.record(auditRecord{Event: "refused", Asker: call.who.Program, Resource: call.resource, Amount: call.amount,
		Answer: "insufficient: " + strconv.FormatInt(missing, 10) + " bytes short even after every lease yields; nobody was asked"})
	return wire.AcquireResult{Outcome: wire.AcquireOutcomeInsufficient, Asked: asked}
}

// The first attempt that cannot grant enters the asking queue in the same
// locked step. Following attempts retain that place.
func (b *Book) acquireAttempt(call *leaseAdmission, first bool, asked []wire.YieldRecord) *wire.AcquireResult {
	var result *wire.AcquireResult
	permission := b.withLeaseMeasurement(call, true, "", func(measurement leaseMeasurement, readErr error, now time.Time) {
		switch {
		case readErr != nil:
			result = &wire.AcquireResult{Outcome: wire.AcquireOutcomeUnavailable, Asked: asked}
		case measurement.pool > 0 && call.amount > measurement.pool && !call.issued:
			result = &wire.AcquireResult{Outcome: wire.AcquireOutcomeInsufficient, Asked: asked}
		case b.measuredFreeLocked(call.resource, measurement, now) >= call.amount:
			lease := b.grantLocked(call.who, call.resource, call.amount)
			result = &wire.AcquireResult{Outcome: wire.AcquireOutcomeAcquired, Lease: &lease, Asked: asked}
		case first:
			b.asking[b.table.poolOf(call.resource)]++
			b.enterWaitingLocked(call.who, call.resource)
		}
	})
	if permission != leasePermitted {
		refused := b.refusedAcquire(call, permission, asked)
		return &refused
	}
	if result != nil {
		switch result.Outcome {
		case wire.AcquireOutcomeAcquired:
			b.record(auditRecord{Event: "acquired", Asker: call.who.Program, Lease: result.Lease.ID,
				Resource: call.resource, Amount: call.amount, Answer: "acquired"})
		case wire.AcquireOutcomeInsufficient:
			b.record(auditRecord{Event: "refused", Asker: call.who.Program,
				Resource: call.resource, Amount: call.amount, Answer: "insufficient"})
		}
	}
	return result
}

// Free reports what a new reservation could take without yielding. It grants
// nothing; AcquireFree remains the atomic admission decision for later work.
func (b *Book) Free(resource string, fresh bool) (int64, error) {
	if b == nil || b.table == nil {
		return 0, errors.New("resource leases: nil book")
	}
	for attempt := 0; attempt < 2; attempt++ {
		measurement, err := b.measureLease(resource, fresh || attempt != 0, attempt == 0)
		if err != nil {
			return 0, err
		}
		b.mu.Lock()
		before := b.currentRevision()
		now := b.now()
		b.expire(now)
		if measurement.basis.same(b.creditBasisLocked(resource, now)) {
			free := b.measuredFreeLocked(resource, measurement, now)
			b.unlockAfterChanges(before)
			return free, nil
		}
		b.unlockAfterChanges(before)
	}
	// A displaced handle reading can be larger than both its instrument
	// row and its former reservation. Without that evidence there is no
	// safe positive lower bound on availability.
	return 0, nil
}

type leaseMeasurement struct {
	basis         leaseCreditBasis
	credit        attribution
	pool          int64
	yieldBaseline int64
	observed      bool
}

// measureLease captures the Book before reading the instrument. Process
// checks and any adapter claims are resolved after releasing the Book lock.
func (b *Book) measureLease(resource string, fresh, refresh bool) (leaseMeasurement, error) {
	b.mu.Lock()
	basis := b.creditBasisLocked(resource, b.now())
	b.mu.Unlock()
	if fresh && refresh && b.table.refresh != nil {
		b.table.refresh()
	}
	observation, err := b.table.measure(resource, fresh)
	if err != nil {
		return leaseMeasurement{basis: basis}, err
	}
	samples := observation.reading.Samples
	var held int64
	for _, sample := range samples {
		held += sample.Amount
	}
	observed := len(samples) != 0
	if observation.capacity <= 0 && !observed {
		for _, claim := range b.table.claimed() {
			if claim.Resource == resource {
				observed = true
				break
			}
		}
	}
	measurement := leaseMeasurement{basis: basis, pool: observation.capacity, yieldBaseline: held, observed: observed}
	if observation.capacity > 0 {
		measurement.credit = b.attributeCredit(basis.bound, basis.borrowed(), held, samples)
	}
	return measurement, nil
}

// measuredFreeLocked spends a validated observation against the current
// leases. An unbound grant made after the reading still spends the pool.
func (b *Book) measuredFreeLocked(resource string, measurement leaseMeasurement, now time.Time) int64 {
	return max(0, b.measuredBalanceLocked(resource, measurement, now))
}

// The signed balance keeps excess occupancy visible when planning a yield:
// freeing a lease must cover both the new grant and any existing deficit.
func (b *Book) measuredBalanceLocked(resource string, measurement leaseMeasurement, now time.Time) int64 {
	granted := map[Subject]int64{}
	observed := measurement.observed
	for _, live := range b.leases {
		if !live.held && !live.RenewBy.After(now) {
			continue
		}
		if b.samePool(live.Resource, resource) {
			granted[live.subject()] += live.Amount
		}
		if live.Resource == resource {
			observed = true
		}
	}
	return poolBalance(measurement.pool, observed, measurement.credit, granted)
}

// AcquireFree is the no-yield acquire (CONTRACT.md RES-L6): Acquire's
// rights decision and table read, then one grant decision under the lock.
// It verifies the decision and measurement and counts current leases in
// that step. It never asks a holder, and replies held during removal.
func (b *Book) AcquireFree(ctx context.Context, who Subject, peer *identity.Peer, resource string, amount int64) wire.AcquireFreeResult {
	asked := []wire.YieldRecord{}
	if ctx.Err() != nil {
		return wire.AcquireFreeResult{Outcome: wire.AcquireFreeOutcomeUnavailable, Asked: asked}
	}
	if resource == "" || amount < 0 || who.Program == "" {
		return wire.AcquireFreeResult{Outcome: wire.AcquireFreeOutcomeInvalid, Asked: asked}
	}
	call := leaseAdmission{ctx: ctx, who: who, resource: resource, amount: amount,
		decide: func() error { return b.holdDecision(ctx, peer, resource) }}
	var lease wire.Lease
	outcome := wire.AcquireFreeOutcomeUnavailable
	permission := b.withLeaseMeasurement(&call, false, "", func(measurement leaseMeasurement, readErr error, now time.Time) {
		switch {
		case readErr != nil:
			return
		case measurement.pool > 0 && amount > measurement.pool:
			outcome = wire.AcquireFreeOutcomeInsufficient
		case b.asking[b.table.poolOf(resource)] > 0 || measurement.pool <= 0 &&
			(measurement.observed || b.leasedLocked(resource, now)) ||
			b.measuredFreeLocked(resource, measurement, now) < amount:
			outcome = wire.AcquireFreeOutcomeHeld
		default:
			lease = b.grantLocked(who, resource, amount)
			outcome = wire.AcquireFreeOutcomeAcquired
		}
	})
	switch permission {
	case leaseReserved:
		outcome = wire.AcquireFreeOutcomeHeld
	case leaseDenied:
		outcome = wire.AcquireFreeOutcomeNotPermitted
		b.record(auditRecord{Event: "refused", Asker: who.Program, Resource: resource, Amount: amount, Answer: "not_permitted"})
	case leaseUnavailable:
		b.record(auditRecord{Event: "refused", Asker: who.Program, Resource: resource, Amount: amount, Answer: "unavailable"})
	}
	return b.finishAcquireFree(who, resource, amount, lease, outcome)
}

func (b *Book) finishAcquireFree(who Subject, resource string, amount int64, lease wire.Lease, outcome wire.AcquireFreeOutcome) wire.AcquireFreeResult {
	result := wire.AcquireFreeResult{Outcome: outcome, Asked: []wire.YieldRecord{}}
	switch outcome {
	case wire.AcquireFreeOutcomeAcquired:
		result.Lease = &lease
		b.record(auditRecord{Event: "acquired", Asker: who.Program, Lease: lease.ID, Resource: resource, Amount: amount, Answer: "acquired"})
	case wire.AcquireFreeOutcomeHeld:
		b.record(auditRecord{Event: "refused", Asker: who.Program, Resource: resource, Amount: amount, Answer: "held"})
	case wire.AcquireFreeOutcomeInsufficient:
		b.record(auditRecord{Event: "refused", Asker: who.Program, Resource: resource, Amount: amount, Answer: "insufficient"})
	}
	return result
}

// holdDecision asks the configured policy for ActionHold on the resource. A
// book without one, and a caller with no peer, read unavailable (RES-L1).
func (b *Book) holdDecision(ctx context.Context, peer *identity.Peer, resource string) error {
	return b.hold.Check(ctx, peer, ActionHold, resource)
}

// kept reports whether the person keeps program's memory: ActionYield on
// that program, decided for the service's own program, read an evaluated
// deny. No rule, no policy and a decision that cannot be obtained all ask
// the holder (RES-L3).
func (b *Book) kept(ctx context.Context, program string) bool {
	if b.yield == nil || program == "" {
		return false
	}
	err := b.yield(ctx, program)
	return err != nil && !errors.Is(err, ErrPolicyUnavailable)
}

// samePool reports whether two resources spend one pool, so a lease on one is
// counted against a request for the other (CONTRACT.md RES-L2).
func (b *Book) samePool(a, c string) bool {
	return a == c || b.table.poolOf(a) == b.table.poolOf(c)
}

func poolBalance(pool int64, observed bool, a attribution, granted map[Subject]int64) int64 {
	if pool <= 0 {
		if !observed {
			// Nothing holds the resource and nothing says what the whole is.
			// There is nobody to ask, and refusing a request against an empty
			// table would make the service useless on a machine with no
			// capacity figure.
			return 1<<62 - 1
		}
		return 0
	}
	free := pool - a.held
	for holder, amount := range granted {
		if short := amount - a.measured[holder]; short > 0 {
			if free < math.MinInt64+short {
				return math.MinInt64
			}
			free -= short
		}
	}
	return free
}

// attribution is who the instrument's samples of one pool are charged to:
// held is the pool's global charge, measured is the credit per subject, and
// owners names, for each sample in order, the subject its bytes are credited
// to. A bound child measured through its own handle is credited through that
// measurement; its PID-only row names the lease's subject as owner and adds
// nothing to measured (RES-T1).
type attribution struct {
	held     int64
	measured map[Subject]int64
	owners   []Subject
}

// leaseCreditFact contains only the lease fields that can affect a reading.
// Renewal, labels and controller attachment do not displace a measurement.
type leaseCreditFact struct {
	id       string
	who      Subject
	resource string
	amount   int64
	pid      int
	start    string
}

func creditFact(live *record) leaseCreditFact {
	return leaseCreditFact{live.ID, live.subject(), live.Resource, live.Amount, live.ProcessPID, live.ProcessStart}
}

type leaseCreditBasis struct {
	bound  map[string]leaseCreditFact
	groups map[string][]leaseCreditFact
}

func (basis leaseCreditBasis) same(current leaseCreditBasis) bool {
	return maps.Equal(basis.bound, current.bound) && maps.EqualFunc(basis.groups, current.groups, slices.Equal)
}

func (basis leaseCreditBasis) borrowed() map[string]int64 {
	borrowed := map[string]int64{}
	for _, group := range basis.groups {
		// A device holding is charged in full until its import is confirmed,
		// which the book cannot observe (RES-L13).
		if strings.HasPrefix(group[0].resource, instrument.CardPrefix) {
			continue
		}
		for _, member := range group[1:] {
			borrowed[member.id] += group[0].amount
		}
	}
	return borrowed
}

// creditBasisLocked copies the live bindings and each holding with its live
// members in order. The copy survives renewals but owns no mutable record.
func (b *Book) creditBasisLocked(resource string, now time.Time) leaseCreditBasis {
	basis := leaseCreditBasis{bound: map[string]leaseCreditFact{}, groups: map[string][]leaseCreditFact{}}
	for _, live := range b.leases {
		if (!live.held && !live.RenewBy.After(now)) || !b.samePool(live.Resource, resource) {
			continue
		}
		fact := creditFact(live)
		if fact.pid > 0 && fact.start != "" {
			basis.bound[live.ID] = fact
		}
		if live.held {
			continue
		}
		for _, member := range b.liveBorrowersLocked(live) {
			if !member.RenewBy.After(now) {
				continue
			}
			if len(basis.groups[live.ID]) == 0 {
				basis.groups[live.ID] = []leaseCreditFact{fact}
			}
			basis.groups[live.ID] = append(basis.groups[live.ID], creditFact(member))
		}
	}
	return basis
}

func (b *Book) attributeCredit(leases map[string]leaseCreditFact, borrowed map[string]int64, held int64, samples []instrument.Sample) attribution {
	bound := map[string]boundCredit{}
	canCredit := b.table.verifiedProcessSamples()
	measured := map[Subject]int64{}
	// children are the bound children measured through their own handle,
	// by PID: the instrument's PID-only row for that PID is charged as it
	// stands and credits nobody, and the handle's figure is credited to
	// the lease's subject once (RES-L2).
	children := map[int]int64{}
	// childOwners is the lease subject of each child in children.
	childOwners := map[int]Subject{}
	// engines are the bound leases measured through a handle; their engine
	// processes are resolved after every lease is read (engineProcesses).
	var engines []leaseCreditFact
	// borrowed is, per borrower lease, the amounts of the holdings of this
	// pool it borrows from. Where the instrument counts an import in the
	// importer's figure too, the bound process of a borrower is charged and
	// credited that much less, floored at zero: the holding's owner already
	// carries those bytes (RES-L13).
	if !b.table.attributesImports() {
		borrowed = nil
	}
	discount := map[int]int64{}
	for _, live := range leases {
		key := strconv.Itoa(live.pid) + "/" + live.start
		if canCredit {
			if _, duplicate := bound[key]; !duplicate {
				if current, err := b.inspect(live.pid); err == nil &&
					current.StartID == live.start && current.Account == live.who.Account {
					bound[key] = boundCredit{live.who, current}
				}
			}
		} else if b.child != nil {
			engines = append(engines, live)
		}
	}
	// rowOwners are engine processes whose handle measurement failed: their
	// PID-only rows credit the lease's subject, so the lease and the row
	// are charged as the larger of the two (RES-L2).
	rowOwners := map[int]Subject{}
	for _, live := range engines {
		for _, p := range b.engineProcesses(live, samples) {
			if _, duplicate := children[p.PID]; duplicate {
				continue
			}
			if _, duplicate := rowOwners[p.PID]; duplicate {
				continue
			}
			less := int64(0)
			if p.PID == live.pid {
				less = borrowed[live.id]
			}
			if used, err := b.child(p.PID, p.StartID); err == nil && used >= 0 {
				children[p.PID] = used
				childOwners[p.PID] = live.who
				if less > 0 {
					discount[p.PID] = less
				}
				measured[live.who] += max(0, used-less)
			} else if p.confirmed {
				rowOwners[p.PID] = live.who
				if less > 0 {
					discount[p.PID] = less
				}
			}
		}
	}
	rows := map[int]int64{}
	for _, sample := range samples {
		_, child := children[sample.PID]
		_, owned := rowOwners[sample.PID]
		if (child || owned) && sample.StartID == "" {
			rows[sample.PID] += sample.Amount
		}
	}
	for pid, used := range children {
		// The global charge is the larger of the two figures, less what a
		// borrower imported from a holding (RES-L13).
		held += max(0, max(used, rows[pid])-discount[pid]) - rows[pid]
	}
	for pid := range rowOwners {
		held -= min(rows[pid], discount[pid])
	}
	owners := make([]Subject, len(samples))
	for i, sample := range samples {
		if _, child := children[sample.PID]; child && sample.StartID == "" {
			owners[i] = childOwners[sample.PID]
			continue
		}
		owner := Subject{Program: sample.Program, Account: sample.Account}
		if owner.Program == "" {
			owner.Program = sample.Image
		}
		if subject, ok := rowOwners[sample.PID]; ok && sample.StartID == "" {
			owner = subject
		}
		if sample.StartID != "" {
			key := strconv.Itoa(sample.PID) + "/" + sample.StartID
			if credited, ok := bound[key]; ok && sample.Account == credited.subject.Account {
				owner = credited.subject
			} else if credited, ok := b.descendantCredit(sample, bound); ok {
				owner = credited
			}
		}
		owners[i] = owner
		measured[owner] += sample.Amount
	}
	for pid, subject := range rowOwners {
		measured[subject] -= min(rows[pid], discount[pid])
	}
	return attribution{held: held, measured: measured, owners: owners}
}

// prepareTableCredit captures the Book before Table reads. The result names
// each sampled subject's oldest lease only while its evidence still matches.
func (b *Book) prepareTableCredit(resource string) tableCredit {
	b.mu.Lock()
	basis := b.creditBasisLocked(resource, b.now())
	b.mu.Unlock()
	return func(samples []instrument.Sample) ([]string, bool) {
		credit := b.attributeCredit(basis.bound, basis.borrowed(), 0, samples)
		b.mu.Lock()
		before := b.currentRevision()
		now := b.now()
		b.expire(now)
		if !basis.same(b.creditBasisLocked(resource, now)) {
			b.unlockAfterChanges(before)
			return nil, false
		}
		oldest := map[Subject]*record{}
		for _, live := range b.leases {
			if !b.samePool(live.Resource, resource) {
				continue
			}
			if was, ok := oldest[live.subject()]; !ok || live.Since.Before(was.Since) ||
				live.Since.Equal(was.Since) && live.ID < was.ID {
				oldest[live.subject()] = live
			}
		}
		out := make([]string, len(samples))
		for i, owner := range credit.owners {
			if live, ok := oldest[owner]; ok {
				out[i] = live.ID
			}
		}
		b.unlockAfterChanges(before)
		return out, true
	}
}

// engineProcess is one process of a bound engine: the bound process or one
// of its direct children inside the engine's folder. confirmed is set when
// the process at that PID was inspected again and is that generation, so
// its PID-only row may stand in for a failed handle measurement.
type engineProcess struct {
	PID       int
	StartID   string
	confirmed bool
}

// engineProcesses is a handle-measured lease's engine: its bound process,
// then each direct child of it that the instrument shows holding the
// resource, runs as the same account, started after it, and runs an image
// inside the engine's folder (engineFolder). A venv launcher is the bound
// process of a Python engine and the interpreter it starts holds the
// memory; without the child, that memory was charged as foreign use beside
// the lease's full reservation (RES-L2). Only one level is followed.
func (b *Book) engineProcesses(live leaseCreditFact, samples []instrument.Sample) []engineProcess {
	bound, err := b.inspect(live.pid)
	if err != nil || bound.PID != live.pid || bound.StartID != live.start || bound.Account != live.who.Account {
		return []engineProcess{{PID: live.pid, StartID: live.start}}
	}
	out := []engineProcess{{PID: live.pid, StartID: live.start, confirmed: true}}
	path := engineFolder(bound.Image)
	if path == "" {
		return out
	}
	folder, err := fileid.Open(context.Background(), fileid.Self, path, fileid.Options{})
	if err != nil {
		return out
	}
	defer folder.Close()
	folderID := folder.FileID()
	resolved := folderID.Path()
	if !folderID.IsDir() || filepath.Dir(resolved) == resolved {
		return out
	}
	if base, ok := venvEngineFolder(folder); ok {
		defer base.Close()
		folder = base
	}
	for _, sample := range samples {
		if sample.PID <= 0 || sample.PID == live.pid || sample.StartID != "" {
			continue
		}
		child, err := b.inspect(sample.PID)
		if err != nil || child.PID != sample.PID || child.ParentPID != live.pid || child.StartID == "" ||
			child.Account != live.who.Account || child.Started.IsZero() || child.Started.Before(bound.Started) ||
			!insideFolder(child.Image, folder) {
			continue
		}
		out = append(out, engineProcess{PID: child.PID, StartID: child.StartID, confirmed: true})
	}
	return out
}

// engineFolder names the initial directory of the observed process image.
// engineProcesses resolves the directory before crediting any child.
func engineFolder(image string) string {
	if !filepath.IsAbs(image) || fileid.LocalPath(image) != nil {
		return ""
	}
	dir := filepath.Dir(filepath.Clean(image))
	// A volume root holds every program on the volume; an engine there has
	// no folder of its own, and only its bound process is its own.
	if filepath.Dir(dir) == dir {
		return ""
	}
	return dir
}

// venvEngineFolder admits the enclosing engine directory for the standard
// virtualenv layout. The launcher and marker must be reached from that
// held directory without following a link inside it.
func venvEngineFolder(launcher fileid.Handle) (fileid.Handle, bool) {
	var none fileid.Handle
	launcherID := launcher.FileID()
	name := filepath.Base(launcherID.Path())
	if name != "Scripts" && name != "bin" {
		return none, false
	}
	venv := filepath.Dir(launcherID.Path())
	parent := filepath.Dir(venv)
	if filepath.Dir(parent) == parent {
		return none, false
	}
	engine, err := fileid.Open(context.Background(), fileid.Self, parent, fileid.Options{})
	if err != nil {
		return none, false
	}
	keep := false
	defer func() {
		if !keep {
			engine.Close()
		}
	}()
	actual := engine.FileID().Path()
	if filepath.Dir(actual) == actual {
		return none, false
	}
	venvDir, err := engine.Beneath(filepath.Base(venv), fileid.Options{})
	if err != nil {
		return none, false
	}
	defer venvDir.Close()
	scripts, err := venvDir.Beneath(name, fileid.Options{})
	if err != nil {
		return none, false
	}
	defer scripts.Close()
	if !scripts.FileID().Equal(launcherID) {
		return none, false
	}
	marker, err := venvDir.Beneath("pyvenv.cfg", fileid.Options{})
	if err != nil {
		return none, false
	}
	defer marker.Close()
	info, err := marker.File().Stat()
	if err != nil || !info.Mode().IsRegular() {
		return none, false
	}
	relation, err := launcher.Relate(engine)
	if err != nil || relation.Kind != fileid.RelationInside {
		return none, false
	}
	keep = true
	return engine, true
}

// insideFolder checks the live image against the held engine directory.
func insideFolder(path string, folder fileid.Handle) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	image, err := fileid.Open(context.Background(), fileid.Self, path, fileid.Options{})
	if err != nil {
		return false
	}
	defer image.Close()
	relation, err := image.Relate(folder)
	return err == nil && !image.FileID().IsDir() && relation.Kind == fileid.RelationInside
}

// boundCredit is a live lease's rechecked process generation, local to one
// locked accounting calculation. It carries no new binding authority.
type boundCredit struct {
	subject Subject
	process instrument.ProcessInfo
}

// descendantCredit reconciles generation-bearing Linux samples with the
// reservation of their bound ancestor. PID-only instruments never populate
// bound. Global measured bytes stay charged; only reservation credit moves.
func (b *Book) descendantCredit(sample instrument.Sample, bound map[string]boundCredit) (Subject, bool) {
	var none Subject
	if len(bound) == 0 || sample.PID <= 0 || sample.StartID == "" || sample.Account == "" {
		return none, false
	}
	leaf, err := b.inspect(sample.PID)
	if err != nil || leaf.PID != sample.PID || leaf.StartID != sample.StartID ||
		leaf.Account != sample.Account || leaf.BootID == "" || leaf.StartTicks == 0 {
		return none, false
	}
	// No ancestor older than the earliest relevant bound generation can
	// match. This ends the walk at that generation instead of requiring
	// observation of unrelated ancestors above every lease's process.
	var earliest uint64
	for _, root := range bound {
		p := root.process
		if p.Account == leaf.Account && p.BootID == leaf.BootID && p.StartTicks > 0 &&
			(earliest == 0 || p.StartTicks < earliest) {
			earliest = p.StartTicks
		}
	}
	if earliest == 0 {
		return none, false
	}
	chain := make([]instrument.ProcessInfo, 0, 8)
	seen := map[int]bool{}
	owners := map[Subject]bool{}
	current := leaf
	for depth := 0; depth < 128; depth++ {
		if current.PID <= 0 || seen[current.PID] {
			return none, false
		}
		seen[current.PID] = true
		chain = append(chain, current)
		key := strconv.Itoa(current.PID) + "/" + current.StartID
		if root, ok := bound[key]; ok && root.subject.Account == current.Account &&
			sameCreditProcess(root.process, current) {
			owners[root.subject] = true
		}
		if current.StartTicks <= earliest {
			if len(owners) != 1 {
				return none, false
			}
			for i := len(chain) - 1; i >= 0; i-- {
				again, err := b.inspect(chain[i].PID)
				if err != nil || !sameCreditProcess(chain[i], again) {
					return none, false
				}
			}
			for owner := range owners {
				return owner, true
			}
		}
		parent, err := b.inspect(current.ParentPID)
		if err != nil || parent.PID != current.ParentPID || parent.StartID == "" ||
			parent.Account != leaf.Account || parent.BootID != leaf.BootID ||
			parent.StartTicks == 0 || parent.StartTicks >= current.StartTicks {
			return none, false
		}
		current = parent
	}
	return none, false
}

func sameCreditProcess(a, c instrument.ProcessInfo) bool {
	// Started is Linux's approximate wall-clock description. The raw boot
	// and ticks, including the observed parent link, establish identity.
	return a.PID == c.PID && a.ParentPID == c.ParentPID && a.StartID == c.StartID &&
		a.Account == c.Account && a.BootID == c.BootID && a.StartTicks == c.StartTicks
}

// ask puts the yield requests of one Acquire, in the contract's order: the
// leases on this resource in the order their grants say, then it stops
// (RES-L2). It returns every ask it made, whatever each answered.
func (b *Book) ask(call *leaseAdmission, deadline time.Time, run *arbitration) ([]wire.YieldRecord, int64, leasePermission) {
	asked := []wire.YieldRecord{}
	issued := map[string]bool{}
	for b.now().Before(deadline) {
		plan, permission := b.plan(call, run, issued)
		if permission != leasePermitted {
			return asked, 0, permission
		}
		if !plan.feasible {
			if !call.issued {
				return asked, plan.missing, leasePermitted
			}
			return asked, 0, leasePermitted
		}
		var replan bool
		for _, live := range plan.borrowersFirst() {
			question, disposition, permission := b.poseForAcquire(call, plan, live, deadline, run.pending)
			if permission != leasePermitted || disposition == yieldStop {
				return asked, 0, permission
			}
			if disposition == yieldReplan {
				replan = true
				break
			}
			if question.q != nil {
				call.issued = true
				issued[live.ID] = true
				asked = append(asked, b.awaitAnswer(call.ctx, question, deadline, run))
				if run.pending != nil && call.ctx.Err() == nil {
					b.clearPendingWord(run.pending)
				}
				replan = true
				break
			}
		}
		if !replan {
			break
		}
	}
	return asked, 0, leasePermitted
}

type yieldDisposition uint8

const (
	yieldSkip yieldDisposition = iota
	yieldReplan
	yieldStop
)

// poseForAcquire publishes only while the whole cover matches the current
// decision, measurement and lease roster.
func (b *Book) poseForAcquire(call *leaseAdmission, plan leasePlan, live *record, deadline time.Time, pending *pendingAcquire) (posed, yieldDisposition, leasePermission) {
	began := b.now()
	var sibling string
	if live.Resource != call.resource {
		sibling = live.Resource
	}
	var question posed
	disposition := yieldSkip
	permission := b.withLeaseMeasurement(call, true, sibling, func(measurement leaseMeasurement, readErr error, now time.Time) {
		if !now.Before(deadline) {
			disposition = yieldStop
			return
		}
		space := b.yieldSpaceLocked(call.resource, measurement, readErr, now)
		if space.readable && (space.pool > 0 && call.amount > space.pool || space.balance >= call.amount) {
			disposition = yieldStop
			return
		}
		if plan.generation != call.generation || !plan.stillCovers(space, call.amount) ||
			!plan.basis.same(measurement.basis) || !b.matchesLeaseRosterLocked(call.resource, now, plan.roster) {
			disposition = yieldReplan
			return
		}
		if len(b.liveBorrowersLocked(live)) != 0 {
			return
		}
		b.noteWaitingLocked(call.who, live.Resource, live.subject())
		question = b.poseLocked(call.who, live, live.Resource, pending, nil, began, live.Label, measurement.yieldBaseline)
	})
	if question.q != nil {
		b.observe.Advance()
	}
	return question, disposition, permission
}

// measured is what the instrument attributes to this resource now. A holder's
// engine can run in processes the instrument does not attribute to its lease,
// so the bytes a yield freed are read from the resource's total, not from one
// row.
func (b *Book) measured(resource, _ string) int64 {
	state, err := b.table.Holders(resource, true)
	if err != nil {
		return 0
	}
	return state.Held
}

// settled waits for the bytes to leave the instrument and returns how many
// did. It returns as soon as the figure falls, which the measurement showed
// happens within one poll of the engine's own answer.
func (b *Book) settled(ctx context.Context, host *Host, resource string, before int64, deadline time.Time) int64 {
	bound := b.now().Add(b.settle)
	if bound.After(deadline) {
		bound = deadline
	}
	for {
		if ctx.Err() != nil || !host.admitsBorrowerOperation() {
			return 0
		}
		state, err := b.table.Holders(resource, true)
		if err == nil {
			if freed := before - state.Held; freed > 0 {
				return freed
			}
		}
		if !b.now().Before(bound) {
			return 0
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(settlePoll):
		}
	}
}

// plan is the eviction a request for amount needs before anybody is asked
// (RES-L9): the smallest set of live leases on this resource's pool whose
// grants cover what is short, the asker's own other leases among them, so
// a provider swapping one model for another asks its own idle model first.
// A lease frees at least its grant once its holder yields: its unoccupied
// part leaves the reservation, its measured part leaves the instrument.
// The set is the one freeing the fewest bytes, then the one with the fewest
// leases, asked in the order their grants say (leaseOrder).
//
// feasible is false when even every lease yielding leaves amount short;
// short is then how many bytes are missing. A non-nil run leaves out the
// leases whose memory the person keeps (RES-L3).
type leasePlan struct {
	set        []*record
	kept       []*record
	feasible   bool
	short      int64
	missing    int64
	generation uint64
	space      yieldSpace
	cover      coverRange
	basis      leaseCreditBasis
	roster     map[string]*record
}

type yieldSpace struct {
	pool     int64
	balance  int64
	readable bool
}

func (space yieldSpace) shortfall(amount int64) (int64, bool) {
	if space.balance < amount-math.MaxInt64 {
		return math.MaxInt64, false
	}
	return amount - space.balance, true
}

func (plan leasePlan) stillCovers(space yieldSpace, amount int64) bool {
	if space.readable != plan.space.readable || (space.pool > 0) != (plan.space.pool > 0) {
		return false
	}
	if !space.readable || space.pool <= 0 {
		return true
	}
	short, ok := space.shortfall(amount)
	return ok && short > plan.cover.above && short <= plan.cover.through
}

func (b *Book) yieldSpaceLocked(resource string, measurement leaseMeasurement, readErr error, now time.Time) yieldSpace {
	if readErr != nil {
		return yieldSpace{}
	}
	return yieldSpace{pool: measurement.pool, balance: b.measuredBalanceLocked(resource, measurement, now), readable: true}
}

func (b *Book) plan(call *leaseAdmission, run *arbitration, issued map[string]bool) (leasePlan, leasePermission) {
	for {
		if run != nil {
			if permission := b.leasePermission(call, true); permission != leasePermitted {
				return leasePlan{}, permission
			}
			// Cache the person's existing keep switch for each holder.
			// Newly encountered programs are decided outside the Book.
			for _, live := range b.leaseOrder(call.resource) {
				b.keeps(run, live)
			}
		}
		var plan leasePlan
		var unresolved bool
		permission := b.withLeaseMeasurement(call, true, "", func(measurement leaseMeasurement, readErr error, now time.Time) {
			order := b.livePoolLeasesLocked(call.resource, now)
			plan.generation = call.generation
			plan.space = b.yieldSpaceLocked(call.resource, measurement, readErr, now)
			plan.basis = measurement.basis
			if issued != nil {
				plan.roster = make(map[string]*record, len(order))
				for _, live := range order {
					plan.roster[live.ID] = live
				}
			}
			var askable []*record
			for _, live := range order {
				if run != nil && !live.subject().same(run.who) {
					kept, decided := run.keeps[live.Program]
					if !decided {
						unresolved = true
						return
					}
					if kept {
						plan.kept = append(plan.kept, live)
						continue
					}
				}
				if issued != nil && (issued[live.ID] || plan.blockedHolding(live, run, issued)) {
					continue
				}
				askable = append(askable, live)
			}
			if !plan.space.readable || plan.space.pool <= 0 {
				plan.set, plan.feasible = askable, true
				return
			}
			short, ok := plan.space.shortfall(call.amount)
			if !ok {
				plan.short, plan.missing = short, short
				return
			}
			if call.amount > plan.space.pool {
				plan.short, plan.missing = call.amount-plan.space.pool, call.amount-plan.space.pool
				return
			}
			if short <= 0 {
				plan.feasible = true
				return
			}
			var total int64
			for _, live := range order {
				total += min(live.Amount, short-total)
			}
			plan.missing = short - total
			var all int64
			for _, live := range askable {
				all += min(live.Amount, short-all)
			}
			if all < short {
				plan.short = short - all
				return
			}
			plan.set, plan.feasible, plan.short = askable, true, short
		})
		if !unresolved {
			orderLeases(plan.kept)
			orderLeases(plan.set)
			if plan.feasible && plan.short > 0 {
				plan.set, plan.cover = smallestCover(plan.set, plan.short)
			}
			return plan, permission
		}
	}
}

func (b *Book) matchesLeaseRosterLocked(resource string, now time.Time, roster map[string]*record) bool {
	current := b.livePoolLeasesLocked(resource, now)
	if len(current) != len(roster) {
		return false
	}
	for _, live := range current {
		if roster[live.ID] != live {
			return false
		}
	}
	return true
}

// coverRange is the shortfall interval in which the selected set is still
// the same output of the existing ranking.
type coverRange struct {
	above   int64
	through int64
}

// smallestCover is the subset of order whose grants sum to at least short
// with the fewest bytes, then the fewest leases, kept in order. A long
// order is covered greedily in order instead.
func smallestCover(order []*record, short int64) ([]*record, coverRange) {
	const exact = 16
	if len(order) > exact {
		var out []*record
		var before, sum int64
		for _, live := range order {
			if sum >= short {
				break
			}
			out = append(out, live)
			before = sum
			sum += live.Amount
		}
		return out, coverRange{above: before, through: sum}
	}
	best, bestSum, bestCount := -1, int64(0), 0
	var below int64
	for mask := 1; mask < 1<<len(order); mask++ {
		var sum int64
		count := 0
		for i, live := range order {
			if mask&(1<<i) != 0 {
				sum += live.Amount
				count++
			}
		}
		if sum < short {
			below = max(below, sum)
			continue
		}
		if best < 0 || sum < bestSum || sum == bestSum && count < bestCount {
			best, bestSum, bestCount = mask, sum, count
		}
	}
	var out []*record
	for i, live := range order {
		if best&(1<<i) != 0 {
			out = append(out, live)
		}
	}
	return out, coverRange{above: below, through: bestSum}
}

// askable is leaseOrder less the leases whose memory the person keeps from
// run's asker; a nil run leaves out none.
// keptRecords is one refused record for each lease on resource's pool whose
// memory the person keeps from run's asker: the holder is never asked, and
// the record says why (RES-L3).
func (b *Book) keptRecords(run *arbitration, kept []*record) []wire.YieldRecord {
	var out []wire.YieldRecord
	for _, live := range kept {
		word := AnswerRefused
		if title := identity.ProgramFileTitle(live.Program); title != "" {
			word += ": the person keeps " + title + "'s memory"
		}
		b.record(auditRecord{Event: "ask", Asker: run.who.Program, Holder: live.Program, Lease: live.ID,
			Resource: live.Resource, Requested: live.Amount, Answer: word})
		out = append(out, wire.YieldRecord{Holder: live.Program, Answer: word})
	}
	return out
}

// leaseOrder is the live leases on this resource's pool, in the order their
// grants say. A grant that names no order is asked after the grants that do,
// and two leases under one grant are asked oldest first.
func (b *Book) leaseOrder(resource string) []*record {
	b.mu.Lock()
	out := b.livePoolLeasesLocked(resource, b.now())
	b.mu.Unlock()
	orderLeases(out)
	return out
}

func (b *Book) livePoolLeasesLocked(resource string, now time.Time) []*record {
	var out []*record
	for _, live := range b.leases {
		if (live.held || live.RenewBy.After(now)) && b.samePool(live.Resource, resource) {
			out = append(out, live)
		}
	}
	return out
}

func orderLeases(out []*record) {
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Grant != out[j].Grant {
			if out[i].Grant == "" || out[j].Grant == "" {
				return out[j].Grant == ""
			}
			return out[i].Grant < out[j].Grant
		}
		return out[i].Since.Before(out[j].Since)
	})
}

// askLease puts one yield request to a holder that implements the contract and
// waits for its answer. A holder that never observes is recorded unanswered
// (RES-L3).
func (b *Book) askLease(ctx context.Context, who Subject, live *record, resource string, deadline time.Time, run *arbitration) wire.YieldRecord {
	if run == nil || run.pending == nil {
		return b.awaitAnswer(ctx, b.pose(who, live, resource, nil, nil), deadline, run)
	}
	defer func() {
		if ctx.Err() == nil {
			b.clearPendingWord(run.pending)
		}
	}()
	return b.awaitAnswer(ctx, b.pose(who, live, resource, run.pending, nil), deadline, run)
}

// A posed yield request: the question waiting for one holder's answer and
// what the asker read before it was put.
type posed struct {
	who      Subject
	live     *record
	resource string
	q        *question
	began    time.Time
	label    string
	before   int64
}

// pose puts one yield request to live's holder; from its return the
// request is in the page Observe reads.
func (b *Book) pose(who Subject, live *record, resource string, pending *pendingAcquire, host *Host) posed {
	began := b.now()
	b.mu.Lock()
	label := live.Label
	b.mu.Unlock()
	before := b.measured(resource, live.Program)
	b.noteWaiting(who, resource, live.subject())
	b.mu.Lock()
	question := b.poseLocked(who, live, resource, pending, host, began, label, before)
	b.mu.Unlock()
	b.observe.Advance()
	return question
}

func (b *Book) poseLocked(who Subject, live *record, resource string, pending *pendingAcquire, host *Host, began time.Time, label string, before int64) posed {
	b.seq++
	q := &question{holder: live.subject(), lease: live.ID, seq: b.seq, done: make(chan struct{}), before: before, host: host,
		request: wire.YieldRequest{ID: "ask-" + strconv.FormatUint(b.seq, 10), Resource: resource,
			Amount: live.Amount, Reason: who.Program, At: stamp(began), Lease: live.ID}}
	b.waiting[q.seq] = q
	if pending != nil && strings.HasPrefix(resource, cardPrefix) && !live.subject().same(who) {
		b.setPendingWordLocked(pending, WaitingAnotherApp)
	}
	return posed{who: who, live: live, resource: resource, q: q, began: began, label: label, before: before}
}

// awaitAnswer waits for the answer to a posed request until deadline,
// confirms a yield against the instrument and records it (RES-L3).
func (b *Book) awaitAnswer(ctx context.Context, asked posed, deadline time.Time, run *arbitration) wire.YieldRecord {
	who, live, resource, q, began, label, before := asked.who, asked.live, asked.resource, asked.q, asked.began, asked.label, asked.before
	defer func() {
		b.mu.Lock()
		delete(b.waiting, q.seq)
		b.mu.Unlock()
		b.observe.Advance()
	}()
	answer := func(word string, freed int64) wire.YieldRecord {
		took := b.now().Sub(began).Milliseconds()
		b.record(auditRecord{Event: "ask", Asker: who.Program, Holder: live.Program, Lease: live.ID,
			Resource: resource, Amount: freed, Requested: live.Amount, Answer: word, TookMS: took})
		return wire.YieldRecord{Holder: live.Program, Amount: freed, Answer: word, TookMs: took}
	}
	wait := time.Until(deadline)
	if wait < 0 {
		wait = 0
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	timedOut := false
	select {
	case <-q.done:
	case <-timer.C:
		timedOut = true
	case <-ctx.Done():
	}
	b.mu.Lock()
	select {
	case <-q.done:
	default:
		q.ended = true
		b.mu.Unlock()
		record := answer(AnswerUnanswered, 0)
		if timedOut {
			b.endUnansweredSelfBound(live, q, began)
		}
		return record
	}
	recordedAnswer, recordedReason := q.answer, q.reason
	b.mu.Unlock()
	if recordedAnswer == wire.YieldAnswerRefused {
		word := AnswerRefused
		if recordedReason == legacyBusyReason {
			recordedReason = reasonBusyRequest
		}
		if recordedReason != "" {
			word += ": " + oneLine(recordedReason)
		}
		return answer(word, 0)
	}
	// yielded is confirmed against the instrument before the asker is told.
	freed := b.settled(ctx, q.host, resource, before, deadline)
	if freed <= 0 {
		return answer(AnswerUnanswered, 0)
	}
	b.release(ctx, live.ID, "yielded")
	record := answer(AnswerYielded, freed)
	if run != nil {
		run.freed = append(run.freed, freedYield{holder: live.Program, lease: live.ID, label: label,
			resource: resource, amount: freed, took: record.TookMs})
	}
	return record
}

// endUnansweredSelfBound ends a lease bound to its holder's own process
// whose yield request stayed unanswered for the asker's whole YieldWait:
// the holder's silence ends it, as a missed renewal ends a clock lease
// (RES-L3, RES-L4). Silence is judged as a renewal is: the request stood
// at least one lease lifetime and the holder's Observe never returned it.
// An asker's short YieldWait, or a holder that read the request and is
// still deciding, ends nothing. A holder that refused, or answers later,
// keeps its lease.
func (b *Book) endUnansweredSelfBound(live *record, q *question, began time.Time) {
	b.mu.Lock()
	silent := !q.delivered && b.now().Sub(began) >= b.lifetime
	ended := silent && b.leases[live.ID] == live && live.HolderPID > 0 && live.ProcessPID == 0
	if ended {
		delete(b.leases, live.ID)
		b.save()
	}
	b.mu.Unlock()
	if ended {
		b.record(auditRecord{Event: "released", Asker: live.Program, Lease: live.ID, Resource: live.Resource,
			Amount: live.Amount, Answer: "yield unanswered"})
	}
}

// leasedLocked reports whether a live lease of resource exists. A resource
// with no pool is free to a no-yield acquire only while nothing holds it,
// and a lease granted since the table was read holds it (RES-L6). The
// caller holds the lock.
func (b *Book) leasedLocked(resource string, now time.Time) bool {
	for _, live := range b.leases {
		if (live.held || live.RenewBy.After(now)) && b.samePool(live.Resource, resource) {
			return true
		}
	}
	return false
}

// grantLocked writes one lease and reports it. The caller holds the lock.
func (b *Book) grantLocked(who Subject, resource string, amount int64) wire.Lease {
	b.seq++
	now := b.now()
	live := &record{ID: "lease-" + strconv.FormatUint(b.seq, 10), Resource: resource, Amount: amount,
		Program: who.Program, Account: who.Account, Since: now, RenewBy: now.Add(b.lifetime)}
	b.leases[live.ID] = live
	b.save()
	return live.lease()
}

// Renew extends the caller's own lease (RES-L4). An acquired lease, of a card
// or of awake alike, is renewed only while ActionHold on its resource still
// permits its holder, decided again for each renewal and fail-closed
// (RES-L7): a refusal ends the lease now. A decision that cannot be obtained
// leaves the lease standing with its renew_by unmoved and reports it applied,
// so one transient outage costs the holder nothing, and the lease ends at
// that renew_by only when every decision in the lifetime fails. A refused
// renewal does not wait for its record while a Host serves.
func (b *Book) Renew(who Subject, id string) wire.LeaseChange {
	return b.renew(context.Background(), who, id)
}

func (b *Book) renew(ctx context.Context, who Subject, id string) wire.LeaseChange {
	b.mu.Lock()
	checked := b.leases[id]
	host := b.wakeHost
	b.mu.Unlock()
	if checked == nil || !checked.subject().same(who) {
		return wire.LeaseChange{}
	}
	var err error
	if ctx.Err() != nil {
		err = ErrPolicyUnavailable
	} else if !checked.held {
		if b.standing == nil {
			err = ErrPolicyUnavailable
		} else {
			err = b.standing(ctx, who, ActionHold, checked.Resource)
		}
	}
	b.mu.Lock()
	if b.leases[id] != checked {
		b.mu.Unlock()
		return wire.LeaseChange{}
	}
	before := b.currentRevision()
	now := b.now()
	b.expire(now)
	result, changed, revoked := b.applyRenewal(ctx, host, checked, now, err)
	if changed {
		b.save()
	}
	var tried <-chan struct{}
	if revoked {
		tried = b.queueRecord(revokedLeaseRecord(checked))
	}
	waitRecord := b.waitsForLeaseRecords()
	b.unlockAfterSave(ctx, before, changed && !revoked)
	waitLeaseRecord(waitRecord, tried)
	return result
}

// applyRenewal commits a Standing result with the Book locked. The wake
// boundary orders the update against Host cancellation.
func (b *Book) applyRenewal(ctx context.Context, host *Host, checked *record, now time.Time, decision error) (result wire.LeaseChange, changed, revoked bool) {
	if host != nil {
		host.wakeAdmission.Lock()
		defer host.wakeAdmission.Unlock()
	}
	if !b.standingLease(checked, now) {
		return wire.LeaseChange{}, false, false
	}
	if ctx.Err() != nil || errors.Is(decision, ErrPolicyUnavailable) ||
		decision == nil && !b.standingPermit(host) || decision != nil && !b.standingRefusal(host) {
		lease := checked.lease()
		return wire.LeaseChange{Applied: true, Lease: &lease}, false, false
	}
	if decision != nil {
		delete(b.leases, checked.ID)
		return wire.LeaseChange{}, true, true
	}
	if host != nil {
		checked.restored = false
	}
	if checked.watched {
		// A watched lease lives as long as its bound process; its renew_by
		// stays as written at the bind.
		lease := checked.lease()
		return wire.LeaseChange{Applied: true, Lease: &lease}, false, false
	}
	checked.RenewBy = now.Add(b.lifetime)
	lease := checked.lease()
	return wire.LeaseChange{Applied: true, Lease: &lease}, true, false
}

// bindProcess associates one directly spawned process with the caller's own
// lease. A binding is accounting evidence only: failure leaves the full
// requested reservation in place, and does not revoke an already granted
// lease. recheck keeps the caller's bound process pinned while its parent
// relation is inspected; on Linux the peer exposes no raw start key, and
// this kernel-held pidfd is what establishes that the inspected PID is it.
func (b *Book) bindProcess(ctx context.Context, who Subject, caller identity.Process, id string, pid int64, recheck func() error) wire.ProcessBindResult {
	result := func(outcome wire.ProcessBindOutcome) wire.ProcessBindResult {
		return wire.ProcessBindResult{Outcome: outcome}
	}
	if id == "" || pid <= 0 || pid > int64(^uint(0)>>1) {
		return result(wire.ProcessBindOutcomeInvalid)
	}
	// A child binding credits measured bytes, which needs a measurement of
	// the child; a holder binding its own process credits none.
	if int(pid) != caller.PID && !b.table.verifiedProcessSamples() && b.child == nil {
		return result(wire.ProcessBindOutcomeUnverifiable)
	}
	if caller.PID <= 0 || caller.Recycled || who.Account == "" ||
		(runtime.GOOS == "windows" && caller.StartTime.IsZero()) || recheck == nil || recheck() != nil {
		return result(wire.ProcessBindOutcomeUnverifiable)
	}
	parent, err := b.inspect(caller.PID)
	if err != nil || parent.StartID == "" || parent.Started.IsZero() || parent.Account != who.Account || parent.PID != caller.PID {
		return result(wire.ProcessBindOutcomeUnverifiable)
	}
	// Windows compares the exact creation FILETIME. Linux's peer has no
	// raw start field; recheck retains its pidfd while we inspect the raw
	// boot/tick identity, avoiding a wall-clock tolerance as a proof.
	if runtime.GOOS == "windows" && !parent.Started.Equal(caller.StartTime) ||
		runtime.GOOS == "linux" && (parent.BootID == "" || parent.StartTicks == 0) {
		return result(wire.ProcessBindOutcomeUnverifiable)
	}
	if int(pid) == caller.PID {
		return b.bindHolder(who, parent, id, recheck)
	}
	child, err := b.inspect(int(pid))
	if err != nil || child.StartID == "" || child.Account != who.Account || child.ParentPID != caller.PID || child.PID != int(pid) {
		return result(wire.ProcessBindOutcomeUnverifiable)
	}
	if runtime.GOOS == "linux" {
		if child.BootID == "" || child.BootID != parent.BootID || child.StartTicks < parent.StartTicks {
			return result(wire.ProcessBindOutcomeUnverifiable)
		}
	} else if child.Started.IsZero() || child.Started.Before(parent.Started) {
		return result(wire.ProcessBindOutcomeUnverifiable)
	}
	if recheck() != nil {
		return result(wire.ProcessBindOutcomeUnverifiable)
	}
	b.mu.Lock()
	before := b.currentRevision()
	changed := false
	defer func() { b.unlockAfterSave(ctx, before, changed) }()
	b.expire(b.now())
	live, ok := b.leases[id]
	if !ok || !live.subject().same(who) {
		return result(wire.ProcessBindOutcomeRefused)
	}
	if live.ProcessPID != 0 {
		if live.ProcessPID == int(pid) && live.ProcessStart == child.StartID {
			return result(wire.ProcessBindOutcomeBound)
		}
		return result(wire.ProcessBindOutcomeRefused)
	}
	for _, other := range b.leases {
		if other.ID != id && other.ProcessPID == int(pid) && other.ProcessStart == child.StartID {
			return result(wire.ProcessBindOutcomeRefused)
		}
	}
	live.ProcessPID, live.ProcessStart = int(pid), child.StartID
	if err := b.watchLocked(live, b.now()); err != nil {
		b.queueRecord(auditRecord{Event: "bound", Lease: id, Holder: live.Program,
			Answer: oneLine("the bound process is not watched; the lease stays on its clock: " + err.Error())})
	}
	b.save()
	changed = true
	return result(wire.ProcessBindOutcomeBound)
}

// bindHolder binds the caller's own lease to the caller's own verified
// process (BindProcess with its own PID): the lease lives as long as that
// process, as an engine-bound lease lives with its engine (RES-L4). It
// credits no usage, and one holder may bind every lease it holds.
func (b *Book) bindHolder(who Subject, holder instrument.ProcessInfo, id string, recheck func() error) wire.ProcessBindResult {
	if recheck() != nil {
		return wire.ProcessBindResult{Outcome: wire.ProcessBindOutcomeUnverifiable}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expire(b.now())
	live, ok := b.leases[id]
	if !ok || !live.subject().same(who) || live.ProcessPID != 0 {
		return wire.ProcessBindResult{Outcome: wire.ProcessBindOutcomeRefused}
	}
	if live.HolderPID != 0 {
		if live.HolderPID == holder.PID && live.HolderStart == holder.StartID {
			return wire.ProcessBindResult{Outcome: wire.ProcessBindOutcomeBound}
		}
		return wire.ProcessBindResult{Outcome: wire.ProcessBindOutcomeRefused}
	}
	live.HolderPID, live.HolderStart = holder.PID, holder.StartID
	if err := b.watchLocked(live, b.now()); err != nil {
		b.queueRecord(auditRecord{Event: "bound", Lease: id, Holder: live.Program,
			Answer: oneLine("the holder's process is not watched; the lease stays on its clock: " + err.Error())})
	}
	b.save()
	return wire.ProcessBindResult{Outcome: wire.ProcessBindOutcomeBound}
}

// Release ends the caller's own lease now. While a Host serves, its record
// may still be waiting when Release returns.
func (b *Book) Release(who Subject, id string) wire.LeaseChange {
	return b.releaseFor(context.Background(), who, id)
}

// releaseFor waits for its save until ctx ends while a Host serves.
func (b *Book) releaseFor(ctx context.Context, who Subject, id string) wire.LeaseChange {
	b.mu.Lock()
	before := b.currentRevision()
	live, ok := b.leases[id]
	if !ok || !live.subject().same(who) {
		b.mu.Unlock()
		return wire.LeaseChange{}
	}
	lease := live.lease()
	delete(b.leases, id)
	tried := b.queueRecord(auditRecord{Event: "released", Asker: live.Program, Lease: id, Resource: live.Resource, Amount: live.Amount, Answer: "released"})
	waitRecord := b.waitsForLeaseRecords()
	b.save()
	b.unlockAfterSave(ctx, before, true)
	waitLeaseRecord(waitRecord, tried)
	return wire.LeaseChange{Applied: true, Lease: &lease}
}

// MaxLabel bounds a lease label in bytes (Label).
const MaxLabel = 200

// Label names what the caller's own lease holds, as app: model, for a person
// reading the machine's memory. The text is kept to one line of at most
// MaxLabel bytes; empty clears it. It is display only: it rides on the caller
// owning the lease and carries no authority. A changed label is one audit
// record.
func (b *Book) Label(who Subject, id, text string) wire.LeaseChange {
	return b.label(context.Background(), who, id, text)
}

// label waits for its save until ctx ends while a Host serves.
func (b *Book) label(ctx context.Context, who Subject, id, text string) wire.LeaseChange {
	text = labelText(text)
	b.mu.Lock()
	before := b.currentRevision()
	b.expire(b.now())
	live, ok := b.leases[id]
	if !ok || !live.subject().same(who) {
		b.unlockAfterChanges(before)
		return wire.LeaseChange{}
	}
	changed := live.Label != text
	if changed {
		live.Label = text
		b.save()
	}
	lease := live.lease()
	b.unlockAfterSave(ctx, before, changed)
	if changed {
		b.record(auditRecord{Event: "label", Lease: id, Holder: live.Program, Label: text})
	}
	return wire.LeaseChange{Applied: true, Lease: &lease}
}

// labelText is text as one line of at most MaxLabel bytes, cut at a
// character boundary.
func labelText(text string) string {
	// A label is display text in another program's Panel line: format
	// characters (bidirectional overrides among them) and every control
	// character go.
	text = oneLine(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, text))
	if len(text) <= MaxLabel {
		return text
	}
	cut := MaxLabel
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return strings.TrimSpace(text[:cut])
}

// release ends a lease the service ended itself.
func (b *Book) release(ctx context.Context, id, why string) {
	b.mu.Lock()
	before := b.currentRevision()
	live, ok := b.leases[id]
	if ok {
		delete(b.leases, id)
		b.save()
	}
	b.unlockAfterSave(ctx, before, ok)
	if ok {
		b.record(auditRecord{Event: "released", Asker: live.Program, Lease: id, Resource: live.Resource, Amount: live.Amount, Answer: why})
	}
}

// Observe is the yield requests addressed to this caller since cursor. A
// caller that has none waits up to wait_ms for one.
// Cursors expire when the Book is reopened. Malformed and expired cursors
// return InvalidRequest; the existing leases@1 wire has no distinct gap
// outcome. An empty cursor reads the current pending requests.
func (b *Book) Observe(ctx context.Context, who Subject, cursor string, waitMs int64) (wire.YieldPage, error) {
	return b.observeContext(ctx, who, cursor, waitMs, func() error { return nil })
}

var errObserveBusy = errors.New("resource: observation waiters full")

func validObserveWait(waitMs int64) bool {
	return 0 <= waitMs && waitMs <= MaxObserveWait.Milliseconds()
}

func (b *Book) observeContext(ctx context.Context, who Subject, cursor string, waitMs int64, recheck func() error) (wire.YieldPage, error) {
	if !validObserveWait(waitMs) {
		return wire.YieldPage{}, &wire.ServiceError{Code: wire.ServiceErrorCodeInvalidRequest, Message: "wait_ms is 0..30000"}
	}
	from := uint64(0)
	if cursor != "" {
		epoch, position, ok := strings.Cut(cursor, ":")
		var err error
		from, err = strconv.ParseUint(position, 10, 64)
		if !ok || epoch != b.epoch || err != nil || position != strconv.FormatUint(from, 10) {
			return wire.YieldPage{}, &wire.ServiceError{Code: wire.ServiceErrorCodeInvalidRequest, Message: "invalid or expired yield cursor"}
		}
	}
	var page wire.YieldPage
	outcome, err := b.observe.Wait(ctx, time.Duration(waitMs)*time.Millisecond, watch.Probe{
		Read:    func() (bool, error) { page = b.page(who, from); return len(page.Requests) > 0, nil },
		Recheck: recheck,
	})
	if ctx.Err() != nil {
		return wire.YieldPage{Requests: []wire.YieldRequest{}, Next: b.cursor(from)}, nil
	}
	if err != nil {
		return wire.YieldPage{}, err
	}
	if outcome == watch.Busy {
		return wire.YieldPage{}, errObserveBusy
	}
	return page, nil
}

func (b *Book) cursor(position uint64) string {
	return b.epoch + ":" + strconv.FormatUint(position, 10)
}

func (b *Book) page(who Subject, from uint64) wire.YieldPage {
	b.mu.Lock()
	defer b.mu.Unlock()
	page := wire.YieldPage{Requests: []wire.YieldRequest{}, Next: b.cursor(from)}
	var keys []uint64
	for seq, q := range b.waiting {
		if seq > from && !q.ended && (q.host == nil || !q.host.closingWake()) && q.holder.same(who) {
			keys = append(keys, seq)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	last := from
	for _, seq := range keys {
		b.waiting[seq].delivered = true
		page.Requests = append(page.Requests, b.waiting[seq].request)
		last = seq
	}
	page.Next = b.cursor(last)
	return page
}

// Answer takes this caller's answer to one yield request. While a Host
// serves, a refusal is queued before the ask can finish and Answer does not
// wait for the record to be written.
func (b *Book) Answer(who Subject, request string, answer wire.YieldAnswer, reason string) wire.AnswerResult {
	b.mu.Lock()
	var found *question
	for _, q := range b.waiting {
		if q.request.ID == request && q.holder.same(who) {
			found = q
			break
		}
	}
	if found == nil || found.ended {
		b.mu.Unlock()
		return wire.AnswerResult{}
	}
	var tried <-chan struct{}
	waitRecord := b.waitsForLeaseRecords()
	select {
	case <-found.done:
		b.mu.Unlock()
		return wire.AnswerResult{Recorded: true}
	default:
		if !found.host.admitsBorrowerOperation() {
			b.mu.Unlock()
			return wire.AnswerResult{}
		}
		found.answer, found.reason = answer, reason
		if answer == wire.YieldAnswerRefused {
			tried = b.queueRecord(auditRecord{Event: "refusal", Holder: who.Program, Lease: found.lease,
				Resource: found.request.Resource, Asker: found.request.Reason, Answer: oneLine(reason)})
		}
		close(found.done)
	}
	if found.notice {
		delete(b.waiting, found.seq)
	}
	b.mu.Unlock()
	waitLeaseRecord(waitRecord, tried)
	return wire.AnswerResult{Recorded: true}
}

// signalChanged wakes followExpiry to arm its timer again.
func (b *Book) signalChanged() {
	select {
	case b.renewed <- struct{}{}:
	default:
	}
}

// Expire ends every lease past its renew_by. The host calls it when the
// earliest renew_by passes (followExpiry), so a lease nobody renews stops
// standing between the next asker and the bytes.
func (b *Book) Expire() {
	b.mu.Lock()
	before := b.currentRevision()
	ended := b.expire(b.now())
	var tried <-chan struct{}
	for _, live := range ended {
		tried = b.queueRecord(auditRecord{Event: "released", Asker: live.Program, Lease: live.ID,
			Resource: live.Resource, Amount: live.Amount, Answer: "expired"})
	}
	waits := b.waitsForLeaseRecords()
	b.unlockAfterChanges(before)
	waitLeaseRecord(waits, tried)
}

// expire drops the ended leases. The caller holds the lock.
func (b *Book) expire(now time.Time) []*record {
	var ended []*record
	for id, live := range b.leases {
		if live.held {
			continue
		}
		if !live.RenewBy.After(now) {
			ended = append(ended, live)
			delete(b.leases, id)
		}
	}
	if len(ended) > 0 {
		b.save()
	}
	sort.Slice(ended, func(i, j int) bool { return ended[i].ID < ended[j].ID })
	return ended
}

// Leases is every live lease, oldest first. It is the reader a CLI or a Panel
// uses without going through the table.
func (b *Book) Leases() []wire.Lease {
	b.mu.Lock()
	defer b.unlockAfterChanges(b.currentRevision())
	b.expire(b.now())
	out := make([]wire.Lease, 0, len(b.leases))
	for _, live := range b.leases {
		out = append(out, live.lease())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since < out[j].Since })
	return out
}

// WithNoLease reserves the exact resource while it carries out the effect.
// A live lease or another removal of that resource returns busy.
func (b *Book) WithNoLease(resource string, effect func() error) (busy bool, err error) {
	removed := b.reserveRemoval(resource)
	if removed == nil {
		return true, nil
	}
	defer func() {
		b.mu.Lock()
		delete(b.removals, resource)
		close(removed)
		b.mu.Unlock()
	}()
	return false, effect()
}

func (b *Book) reserveRemoval(resource string) chan struct{} {
	b.mu.Lock()
	defer b.unlockAfterChanges(b.currentRevision())
	if b.removals[resource] != nil {
		return nil
	}
	now := b.now()
	// Retire elapsed rows in this Book before a later call samples the clock.
	b.expire(now)
	for _, live := range b.leases {
		if live.Resource == resource && (live.held || live.RenewBy.After(now)) {
			return nil
		}
	}
	removed := make(chan struct{})
	if b.removals == nil {
		b.removals = make(map[string]chan struct{})
	}
	b.removals[resource] = removed
	return removed
}

func (b *Book) activeRemoval(resource string) <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.removals[resource]
}

func waitRemoval(ctx context.Context, removed <-chan struct{}) bool {
	select {
	case <-removed:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

// save seals a whole immutable copy for the writer. The caller holds the
// Book lock. A failed attempt leaves the in-memory leases in force.
func (b *Book) save() {
	b.pruneGroupsLocked()
	b.pruneWatchesLocked()
	b.syncAwake()
	b.signalChanged()
	b.queueLeaseSnapshot()
}

// queueLeaseSnapshot captures the Book for the counted writer under mu.
func (b *Book) queueLeaseSnapshot() {
	if b.path == "" {
		return
	}
	book := persisted{Profile: leaseProfile, Leases: make([]*record, 0, len(b.leases))}
	for _, live := range b.leases {
		if live.held {
			continue
		}
		book.Leases = append(book.Leases, live)
	}
	sort.Slice(book.Leases, func(i, j int) bool { return book.Leases[i].ID < book.Leases[j].ID })
	data, err := json.MarshalIndent(book, "", "  ")
	if err != nil {
		return
	}
	b.queueSave(append(data, '\n'))
}

// oneLine keeps a reason to one bounded line, so a record stays one record.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 {
			return -1
		}
		return r
	}, s)
	if len(s) > 256 {
		s = s[:256]
	}
	return strings.TrimSpace(s)
}
