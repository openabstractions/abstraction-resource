package service

import (
	"context"
	"errors"
	"strconv"
	"time"

	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	resourceclient "github.com/openabstractions/abstraction-resource/go/client"
)

// A lease lives only while its rule does (CONTRACT.md RES-L7). Acquire
// decides ActionHold before measuring; Standing decides it again for a lease that
// already lives, by the subject the lease names, with no call in flight and
// asking nobody. Renew decides again before it extends a lease, and Recheck
// decides again for every lease the book holds, so a revoked, blocked or
// expired rule ends the leases it kept: card leases and wake leases alike
// (RES-A1 for the platform wake request).

// Recheck decides ActionHold again for the holder of every acquired lease, on
// that lease's resource, and ends each lease whose holder no rule permits any
// more: a revoked, blocked or expired grant (RES-L7). Ending the last wake
// lease that kept the platform wake request releases that request (RES-A1),
// and the holder's next acquire is decided, and asked, as a first one is. A
// decision that could not be obtained ends nothing here; Renew does not move
// renew_by without one, so the lease ends within one lifetime all the same.
// A connection-owned hold is ended by the service that owns its connection,
// which revokes on its own policy.
//
// Recheck is RecheckChecked for callers that keep no error.
//
// Deprecated: use RecheckChecked, which reports every decision it could not
// obtain.
func (b *Book) Recheck(ctx context.Context) {
	//unchecked: the published void form; every OA caller uses RecheckChecked
	_ = b.RecheckChecked(ctx)
}

// RecheckChecked is Recheck that returns every decision it could not obtain,
// joined, while those leases stand. After checking, it waits outside the Book
// lock until no unneeded platform wake request is on or running. This wait
// continues beyond the check context's deadline (abstraction-rights RIGHTS-R23).
func (b *Book) RecheckChecked(ctx context.Context) error {
	err := b.recheckChecked(ctx)
	b.waitUnneededWake()
	return err
}

func (b *Book) recheckChecked(ctx context.Context) error {
	defer b.signalChanged()
	type holding struct {
		who      Subject
		resource string
	}
	b.mu.Lock()
	if err := ctx.Err(); err != nil {
		b.mu.Unlock()
		if b.standing == nil {
			return ErrPolicyUnavailable
		}
		return err
	}
	b.leaseCheck++
	host := b.wakeHost
	held := map[holding][]*record{}
	for _, live := range b.leases {
		if !live.held {
			key := holding{who: live.subject(), resource: live.Resource}
			held[key] = append(held[key], live)
		}
	}
	b.mu.Unlock()
	if b.standing == nil {
		return ErrPolicyUnavailable
	}
	var failure error
	for key, leases := range held {
		if err := ctx.Err(); err != nil {
			return errors.Join(failure, err)
		}
		err := b.standing(ctx, key.who, ActionHold, key.resource)
		if ctx.Err() != nil {
			return errors.Join(failure, ctx.Err())
		}
		if errors.Is(err, ErrPolicyUnavailable) {
			failure = errors.Join(failure, err)
			continue
		}
		failure = errors.Join(failure, b.applyStanding(ctx, host, leases, err == nil))
	}
	return failure
}

// standingPermit applies only to the same live Host or a Book that never
// had a Host. The caller holds the Book lock.
func (b *Book) standingPermit(host *Host) bool {
	return b.wakeHost == host && !b.wakeStopping()
}

// A check without a Host can end a lease. A stopped Host can still end a
// lease until a different Host owns the Book.
func (b *Book) standingRefusal(host *Host) bool {
	return host == nil || b.wakeHost == nil || b.wakeHost == host
}

func (b *Book) standingLease(checked *record, now time.Time) bool {
	return b.leases[checked.ID] == checked && (checked.held || checked.RenewBy.After(now))
}

func (b *Book) applyStanding(ctx context.Context, host *Host, leases []*record, permit bool) error {
	if permit && host == nil {
		return ctx.Err()
	}
	b.mu.Lock()
	before := b.currentRevision()
	now := b.now()
	var revoked []*record
	confirmed := false
	if host != nil {
		host.wakeAdmission.Lock()
	}
	err := ctx.Err()
	if err == nil && !permit && !b.standingRefusal(host) {
		err = ErrPolicyUnavailable
	}
	if err == nil && (!permit || b.standingPermit(host)) {
		for _, checked := range leases {
			if b.leases[checked.ID] != checked {
				continue
			}
			if !permit {
				delete(b.leases, checked.ID)
				revoked = append(revoked, checked)
			} else if checked.restored && checked.RenewBy.After(now) {
				checked.restored = false
				confirmed = true
			}
		}
	}
	if host != nil {
		host.wakeAdmission.Unlock()
	}
	noticed := false
	var tried <-chan struct{}
	for _, live := range revoked {
		noticed = b.noticeRevokedLocked(live, now) || noticed
		tried = b.queueRecord(revokedLeaseRecord(live))
	}
	if len(revoked) != 0 {
		b.save()
	} else if confirmed {
		b.syncAwakeAt(now)
	}
	waits := b.waitsForLeaseRecords()
	b.unlockAfterChanges(before)
	if noticed {
		b.observe.Advance()
	}
	waitLeaseRecord(waits, tried)
	return err
}

// RevokedReason is the reason of the yield request that tells a holder the
// service ended its process-bound lease (RES-L7). The lease is already gone.
const RevokedReason = resourceclient.RevokedReason

// noticeRevokedLocked puts a yield request for a revoked lease bound to a
// process into its holder's Observe, so the holder unloads the component at
// once. A lease on the clock learns at its next renewal. The caller holds
// the lock and advances the observation after unlocking.
func (b *Book) noticeRevokedLocked(live *record, now time.Time) bool {
	if !live.watched {
		return false
	}
	b.seq++
	b.waiting[b.seq] = &question{holder: live.subject(), lease: live.ID, seq: b.seq, done: make(chan struct{}), notice: true,
		request: wire.YieldRequest{ID: "ask-" + strconv.FormatUint(b.seq, 10), Resource: live.Resource,
			Amount: live.Amount, Reason: RevokedReason, At: stamp(now), Lease: live.ID}}
	return true
}

func revokedLeaseRecord(live *record) auditRecord {
	return auditRecord{Event: "released", Asker: live.Program, Lease: live.ID,
		Resource: live.Resource, Amount: live.Amount, Answer: "revoked"}
}
