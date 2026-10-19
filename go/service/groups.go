package service

import (
	"context"
	"errors"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
)

// LendAction is decided for the caller of AddBorrower, RemoveBorrower and
// YieldBorrowers on its holding's resource: the holding side of storage's
// abstraction.storage/borrow (CONTRACT.md RES-L11).
const LendAction = "abstraction.resource/lend"

// MaxBorrowers is the most borrowers one holding's group has (RES-L11).
const MaxBorrowers = 16

// A lease group is one holding and the borrower leases that use memory the
// holding holds (RES-L11). The holding names its borrowers; a member leaves
// when its lease ends and the group ends with the holding (pruneGroupsLocked).

// groupResult is a GroupChangeResult with borrowers as the count.
func groupResult(outcome wire.GroupChangeOutcome, borrowers int) wire.GroupChangeResult {
	return wire.GroupChangeResult{Outcome: outcome, Borrowers: int64(borrowers)}
}

// groupHolding admits the caller of a group method: it must hold holding,
// an acquired lease, and hold LendAction on that lease's resource, decided
// outside the book's lock as every rights decision here is. ok is false
// with the outcome to answer.
func (b *Book) groupHolding(ctx context.Context, who Subject, peer *identity.Peer, holding, method string) (outcome wire.GroupChangeOutcome, ok bool) {
	if ctx.Err() != nil {
		return wire.GroupChangeOutcomeUnavailable, false
	}
	resource, owned := b.groupResource(who, holding)
	if !owned {
		b.record(auditRecord{Event: "refused", Asker: who.Program, AskerLease: holding, Answer: method + ": not_permitted"})
		return wire.GroupChangeOutcomeNotPermitted, false
	}
	switch err := b.hold.Check(ctx, peer, LendAction, resource); {
	case errors.Is(err, ErrPolicyUnavailable):
		b.record(auditRecord{Event: "refused", Asker: who.Program, AskerLease: holding, Resource: resource, Answer: method + ": unavailable"})
		return wire.GroupChangeOutcomeUnavailable, false
	case err != nil:
		b.record(auditRecord{Event: "refused", Asker: who.Program, AskerLease: holding, Resource: resource, Answer: method + ": not_permitted"})
		return wire.GroupChangeOutcomeNotPermitted, false
	}
	return wire.GroupChangeOutcomeApplied, true
}

func (b *Book) groupResource(who Subject, holding string) (string, bool) {
	b.mu.Lock()
	defer b.unlockAfterChanges(b.currentRevision())
	b.expire(b.now())
	live := b.leases[holding]
	if live == nil || live.held || who.Program == "" || !live.subject().same(who) {
		return "", false
	}
	return live.Resource, true
}

// ownedHoldingLocked is the caller's holding again after the decision, nil
// when it ended meanwhile. The caller holds the lock.
func (b *Book) ownedHoldingLocked(who Subject, holding string) *record {
	b.expire(b.now())
	live, ok := b.leases[holding]
	if !ok || live.held || !live.subject().same(who) {
		return nil
	}
	return live
}

// AddBorrower records that borrower uses memory the caller's own lease
// holding holds (RES-L11). borrower must be a live lease that program holds
// as rights names it, of the caller's account and on the holding's pool,
// and neither the holding itself, a holding with borrowers, nor any lease
// while the holding is itself a member. The program is compared with the
// lease's holder under the book's lock, so a lease that ended and whose id
// another program now holds reads not_permitted. Adding a member again
// reads applied.
func (b *Book) AddBorrower(ctx context.Context, who Subject, peer *identity.Peer, holding, borrower, program string) wire.GroupChangeResult {
	if outcome, ok := b.groupHolding(ctx, who, peer, holding, "AddBorrower"); !ok {
		return groupResult(outcome, 0)
	}
	b.mu.Lock()
	before := b.currentRevision()
	group := b.ownedHoldingLocked(who, holding)
	if group == nil {
		b.unlockAfterChanges(before)
		return groupResult(wire.GroupChangeOutcomeNotPermitted, 0)
	}
	count := len(b.liveBorrowersLocked(group))
	member, ok := b.leases[borrower]
	switch {
	case !ok:
		b.unlockAfterChanges(before)
		return groupResult(wire.GroupChangeOutcomeUnknownLease, count)
	case member.Account != who.Account || !identity.SameSubjectProgram(program, member.Program):
		b.unlockAfterChanges(before)
		return groupResult(wire.GroupChangeOutcomeNotPermitted, count)
	case !b.samePool(member.Resource, group.Resource):
		b.unlockAfterChanges(before)
		return groupResult(wire.GroupChangeOutcomeOtherPool, count)
	case member.ID == group.ID || member.held || len(b.liveBorrowersLocked(member)) > 0 || b.memberLocked(group.ID):
		b.unlockAfterChanges(before)
		return groupResult(wire.GroupChangeOutcomeInvalid, count)
	}
	for _, id := range group.Borrowers {
		if id == borrower {
			b.unlockAfterChanges(before)
			return groupResult(wire.GroupChangeOutcomeApplied, count)
		}
	}
	if count >= MaxBorrowers {
		b.unlockAfterChanges(before)
		return groupResult(wire.GroupChangeOutcomeFull, count)
	}
	group.Borrowers = append(b.liveBorrowerIDsLocked(group), borrower)
	count = len(group.Borrowers)
	b.save()
	holder, resource := member.Program, group.Resource
	b.unlockAfterSave(ctx, before, true)
	b.record(auditRecord{Event: "borrower", Asker: who.Program, AskerLease: holding, Holder: holder,
		Lease: borrower, Resource: resource, Answer: "added"})
	return groupResult(wire.GroupChangeOutcomeApplied, count)
}

// RemoveBorrower ends the record that borrower uses the caller's holding. A
// lease that is no member of the group reads applied.
func (b *Book) RemoveBorrower(ctx context.Context, who Subject, peer *identity.Peer, holding, borrower string) wire.GroupChangeResult {
	if outcome, ok := b.groupHolding(ctx, who, peer, holding, "RemoveBorrower"); !ok {
		return groupResult(outcome, 0)
	}
	b.mu.Lock()
	before := b.currentRevision()
	group := b.ownedHoldingLocked(who, holding)
	if group == nil {
		b.unlockAfterChanges(before)
		return groupResult(wire.GroupChangeOutcomeNotPermitted, 0)
	}
	kept := b.liveBorrowerIDsLocked(group)
	removed := false
	for i, id := range kept {
		if id == borrower {
			kept = append(kept[:i:i], kept[i+1:]...)
			removed = true
			break
		}
	}
	if len(kept) == 0 {
		kept = nil
	}
	group.Borrowers = kept
	if removed {
		b.save()
	}
	resource := group.Resource
	b.unlockAfterSave(ctx, before, removed)
	if removed {
		b.record(auditRecord{Event: "borrower", Asker: who.Program, AskerLease: holding, Lease: borrower,
			Resource: resource, Answer: "removed"})
	}
	return groupResult(wire.GroupChangeOutcomeApplied, len(kept))
}

// YieldBorrowers asks every borrower of the caller's holding to yield its
// lease, as Acquire asks a holder (RES-L3): each request names the caller's
// program and reaches the borrower through Observe, and each answer is
// recorded. reason is the caller's words, kept in the record. The call
// returns once every request is put; borrowers is how many were asked.
// The serving Host owns the requests through their records and joins them
// at stop. With no Host the caller must keep the Book and its file available
// until its requests end or a subsequent Host joins them.
func (b *Book) YieldBorrowers(ctx context.Context, who Subject, peer *identity.Peer, holding, reason string) wire.GroupChangeResult {
	batch := b.beginBorrowerBatch()
	if batch == nil {
		return groupResult(wire.GroupChangeOutcomeUnavailable, 0)
	}
	reserved := 0
	defer func() { batch.done(1 + reserved) }()
	if outcome, ok := b.groupHolding(ctx, who, peer, holding, "YieldBorrowers"); !ok {
		return groupResult(outcome, 0)
	}
	host, resource, members, outcome := batch.reserve(who, holding)
	if outcome != wire.GroupChangeOutcomeApplied {
		return groupResult(outcome, 0)
	}
	reserved = len(members)
	b.record(auditRecord{Event: "yield_borrowers", Asker: who.Program, AskerLease: holding, Resource: resource,
		Requested: int64(len(members)), Answer: oneLine(reason)})
	// A borrower answers in its own time; the request stands as long as an
	// Acquire's would (MaxAcquireWait).
	// Each request is in the book before the reply, so a borrower that
	// observes after this call sees it.
	deadline := b.now().Add(MaxAcquireWait)
	wait := context.Background()
	if host != nil {
		wait = host.ctx
	}
	for _, member := range members {
		if !host.admitsBorrowerOperation() {
			break
		}
		asked := b.pose(who, member, member.Resource, nil, host)
		go func() {
			defer batch.done(1)
			b.awaitAnswer(wait, asked, deadline, nil)
		}()
		reserved--
	}
	return groupResult(wire.GroupChangeOutcomeApplied, len(members)-reserved)
}

// borrowerBatch retains one Book-owned count until the admission call and all
// of its reserved requests finish. The count also covers direct Go callers,
// which are outside the listener's WaitGroup.
type borrowerBatch struct {
	book      *Book
	remaining int
}

func (b *Book) beginBorrowerBatch() *borrowerBatch {
	b.mu.Lock()
	defer b.mu.Unlock()
	if host := b.wakeHost; host != nil {
		host.wakeAdmission.Lock()
		defer host.wakeAdmission.Unlock()
	}
	if b.wakeStopping() {
		return nil
	}
	if b.borrowersIdle == nil {
		b.borrowersIdle = make(chan struct{})
	}
	b.borrowerBatches++
	return &borrowerBatch{book: b, remaining: 1}
}

func (batch *borrowerBatch) reserve(who Subject, holding string) (*Host, string, []*record, wire.GroupChangeOutcome) {
	b := batch.book
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	host := b.wakeHost
	if host != nil {
		host.wakeAdmission.Lock()
		defer host.wakeAdmission.Unlock()
	}
	if b.wakeStopping() {
		return nil, "", nil, wire.GroupChangeOutcomeUnavailable
	}
	group := b.leases[holding]
	if group == nil || !group.subject().same(who) || group.held || !group.RenewBy.After(now) {
		return nil, "", nil, wire.GroupChangeOutcomeNotPermitted
	}
	members := b.liveBorrowersLocked(group)
	live := members[:0]
	for _, member := range members {
		if member.RenewBy.After(now) {
			live = append(live, member)
		}
	}
	batch.remaining += len(live)
	return host, group.Resource, live, wire.GroupChangeOutcomeApplied
}

func (batch *borrowerBatch) done(count int) {
	b := batch.book
	b.mu.Lock()
	defer b.mu.Unlock()
	batch.remaining -= count
	if batch.remaining == 0 {
		b.borrowerBatches--
		if b.borrowerBatches == 0 {
			close(b.borrowersIdle)
			b.borrowersIdle = nil
		}
	}
}

// liveBorrowersLocked is the group's members whose leases are live, in the
// order they were added. The caller holds the lock.
func (b *Book) liveBorrowersLocked(group *record) []*record {
	var out []*record
	for _, id := range group.Borrowers {
		if member, ok := b.leases[id]; ok && !member.held && id != group.ID {
			out = append(out, member)
		}
	}
	return out
}

// liveBorrowerIDsLocked is liveBorrowersLocked's ids, in a new slice.
func (b *Book) liveBorrowerIDsLocked(group *record) []string {
	var out []string
	for _, member := range b.liveBorrowersLocked(group) {
		out = append(out, member.ID)
	}
	return out
}

// memberLocked reports whether lease is a member of any group. The caller
// holds the lock.
func (b *Book) memberLocked(lease string) bool {
	for _, group := range b.leases {
		if group.ID == lease {
			continue
		}
		for _, member := range b.liveBorrowersLocked(group) {
			if member.ID == lease {
				return true
			}
		}
	}
	return false
}

// pruneGroupsLocked drops every member whose lease ended. A group whose
// holding ended went with its record. The caller holds the lock.
func (b *Book) pruneGroupsLocked() {
	for _, group := range b.leases {
		if len(group.Borrowers) > 0 {
			group.Borrowers = b.liveBorrowerIDsLocked(group)
		}
	}
}

// hasBorrowers reports whether lease is a holding whose group has a live
// member: it is not asked to yield while one remains (RES-L12).
func (b *Book) hasBorrowers(lease string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	group, ok := b.leases[lease]
	return ok && len(b.liveBorrowersLocked(group)) > 0
}

// blockedHolding excludes a holding whose live borrower cannot be asked
// this round. The plan reads its own group and lease snapshots.
func (plan leasePlan) blockedHolding(live *record, run *arbitration, issued map[string]bool) bool {
	for _, member := range plan.borrowerFacts(live.ID) {
		if plan.roster[member.id] == nil || issued[member.id] ||
			!member.who.same(run.who) && run.keeps[member.who.Program] {
			return true
		}
	}
	return false
}

func (plan leasePlan) borrowerFacts(holding string) []leaseCreditFact {
	if group, ok := plan.basis.groups[holding]; ok {
		return group[1:]
	}
	return nil
}

// borrowersFirst places each holding's captured borrowers before it, each
// lease once (RES-L12). The final Book check validates the same group view.
func (plan leasePlan) borrowersFirst() []*record {
	if len(plan.basis.groups) == 0 {
		return plan.set
	}
	out := make([]*record, 0, len(plan.set))
	placed := map[string]bool{}
	for _, live := range plan.set {
		for _, member := range plan.borrowerFacts(live.ID) {
			if placed[member.id] {
				continue
			}
			placed[member.id] = true
			out = append(out, plan.roster[member.id])
		}
		if !placed[live.ID] {
			placed[live.ID] = true
			out = append(out, live)
		}
	}
	return out
}

func (r *leaseReceiver) AddBorrower(holding, borrowerLease, borrowerProgram string) (wire.GroupChangeResult, error) {
	who, peer, err := r.groupCaller()
	if err != nil {
		return wire.GroupChangeResult{}, err
	}
	if !r.waiting.take(recordCall, who) {
		return groupResult(wire.GroupChangeOutcomeUnavailable, 0), nil
	}
	return r.book.AddBorrower(r.context(), who, peer, holding, borrowerLease, borrowerProgram), nil
}

func (r *leaseReceiver) RemoveBorrower(holding, borrowerLease string) (wire.GroupChangeResult, error) {
	who, peer, err := r.groupCaller()
	if err != nil {
		return wire.GroupChangeResult{}, err
	}
	if !r.waiting.take(recordCall, who) {
		return groupResult(wire.GroupChangeOutcomeUnavailable, 0), nil
	}
	return r.book.RemoveBorrower(r.context(), who, peer, holding, borrowerLease), nil
}

func (r *leaseReceiver) YieldBorrowers(holding, reason string) (wire.GroupChangeResult, error) {
	who, peer, err := r.groupCaller()
	if err != nil {
		return wire.GroupChangeResult{}, err
	}
	if !r.waiting.take(recordCall, who) {
		return groupResult(wire.GroupChangeOutcomeUnavailable, 0), nil
	}
	return r.book.YieldBorrowers(r.context(), who, peer, holding, reason), nil
}

// groupCaller is the rechecked bound caller of a group method.
func (r *leaseReceiver) groupCaller() (Subject, *identity.Peer, error) {
	if err := r.recheck(); err != nil {
		return Subject{}, nil, err
	}
	return r.caller()
}
