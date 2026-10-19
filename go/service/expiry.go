package service

import (
	"context"
	"time"
)

// nextDue is the earliest renew_by among the leases that end on the clock,
// the moment followExpiry acts at. A connection-owned hold ends with its
// connection and a watched lease with its bound process; neither has one.
func (b *Book) nextDue() (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var next time.Time
	found := false
	for _, live := range b.leases {
		if !live.held && !live.watched && (!found || live.RenewBy.Before(next)) {
			next, found = live.RenewBy, true
		}
	}
	return next, found
}

// followExpiry ends each lease when its renew_by passes (RES-L4) and decides
// every remaining lease again at that moment: the lease's own clock. It arms
// one timer for the earliest renew_by and arms it again after each change to
// the leases and each recheck. A book with nothing due waits for its next
// change. A committed rights change and a rule's expiry reach the book
// through the composition's OnChange hook (abstraction-rights RIGHTS-R23).
// Every decision the recheck could not obtain goes to report, and its lease
// stands until a decision refuses it or its renew_by passes. passed, when
// set, is called after each expiry pass. followExpiry returns when ctx ends.
func (b *Book) followExpiry(ctx context.Context, report func(error), passed func()) {
	timer := time.NewTimer(time.Hour)
	stopTimer := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
	stopTimer()
	defer timer.Stop()
	for {
		var due <-chan time.Time
		if next, ok := b.nextDue(); ok {
			timer.Reset(max(next.Sub(b.now()), 0))
			due = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case <-b.renewed:
			stopTimer()
		case <-due:
			b.Expire()
			if err := b.recheckChecked(ctx); err != nil && ctx.Err() == nil && report != nil {
				report(err)
			}
			if passed != nil {
				passed()
			}
		}
	}
}
