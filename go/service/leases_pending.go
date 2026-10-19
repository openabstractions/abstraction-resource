package service

import (
	"context"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	watch "github.com/openabstractions/abstraction-watch/go"
)

type pendingKey struct {
	subject Subject
	request string
}

// Book.mu protects each occurrence, including after its key is reused. A
// parked observer keeps this occurrence and can read its terminal revision.
type pendingAcquire struct {
	word     string
	revision int64
	ended    bool
}

func (b *Book) acquireRequest(ctx context.Context, who Subject, peer *identity.Peer, request, resource string, amount, waitMS int64) wire.AcquireResult {
	key := pendingKey{subject: who, request: request}
	b.mu.Lock()
	if b.pending[key] != nil {
		b.mu.Unlock()
		return wire.AcquireResult{Outcome: wire.AcquireOutcomeInvalid, Asked: []wire.YieldRecord{}}
	}
	pending := &pendingAcquire{revision: 1}
	b.pending[key] = pending
	// An observer parked before this request began adopts it now.
	b.pendingObserve.Advance()
	b.mu.Unlock()
	defer b.endPending(key, pending)
	return b.acquireOccurrence(ctx, who, resource, amount, waitMS, func() error {
		return b.holdDecision(ctx, peer, resource)
	}, pending)
}

func (b *Book) endPending(key pendingKey, pending *pendingAcquire) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.pending, key)
	pending.ended = true
	pending.revision++
	pending.word = ""
	b.pendingObserve.Advance()
}

func (b *Book) clearPendingWord(pending *pendingAcquire) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setPendingWordLocked(pending, "")
}

func (b *Book) setPendingWordLocked(pending *pendingAcquire, word string) {
	if pending.word == word {
		return
	}
	pending.word = word
	pending.revision++
	b.pendingObserve.Advance()
}

func (b *Book) observePending(ctx context.Context, who Subject, request string, revision, waitMS int64, recheck func() error) wire.PendingAcquire {
	if revision == 0 {
		waitMS = 0
	}
	key := pendingKey{subject: who, request: request}
	var pending *pendingAcquire
	var result wire.PendingAcquire
	outcome, err := b.pendingObserve.Wait(ctx, time.Duration(waitMS)*time.Millisecond, watch.Probe{
		Read: func() (bool, error) {
			b.mu.Lock()
			defer b.mu.Unlock()
			if pending == nil {
				// An observer follows the first occurrence it finds and
				// keeps it after the key is reused.
				pending = b.pending[key]
			}
			switch {
			case pending == nil:
				// A key that has not begun answers none at once for
				// revision 0. With a later revision the observer parks until
				// the caller's own AcquireRequest begins or the wait ends, so
				// a client may start following before its acquire arrives.
				result = wire.PendingAcquire{Outcome: wire.PendingOutcomeNone}
				return revision == 0, nil
			case pending.ended:
				result = wire.PendingAcquire{Outcome: wire.PendingOutcomeNone, Revision: pending.revision}
			default:
				result = wire.PendingAcquire{Outcome: wire.PendingOutcomeWaiting, Word: pending.word, Revision: pending.revision}
			}
			return result.Outcome == wire.PendingOutcomeNone || result.Revision != revision, nil
		},
		Recheck: recheck,
	})
	if ctx.Err() != nil || outcome == watch.Busy || outcome == watch.Failed {
		return wire.PendingAcquire{Outcome: wire.PendingOutcomeUnavailable}
	}
	if err != nil {
		return wire.PendingAcquire{Outcome: wire.PendingOutcomeForbidden}
	}
	return result
}
