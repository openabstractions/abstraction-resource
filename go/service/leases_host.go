package service

import (
	"context"
	"errors"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	watch "github.com/openabstractions/abstraction-watch/go"
)

// leaseReceiver answers abstraction.resource/leases@1 for one call. Every
// method names the caller from the binding the host rechecked; a caller whose
// program cannot be named holds nothing, because a lease is a grant to a
// program and a grant to nobody is not a grant.
type leaseReceiver struct {
	book     *Book
	call     *listen.FramedCall
	ctx      context.Context
	owner    string
	enforcer func(context.Context, *identity.Peer, string, string) bool
	waiting  *leaseCall
	// parked is an admitted parked Observe on a kept local session.
	parked bool
}

func (r *leaseReceiver) recheck() error {
	if r.call == nil {
		return &wire.ServiceError{Code: wire.ServiceErrorCodeCallerRefused, Message: "caller is not bound"}
	}
	if err := r.call.Recheck(); err != nil {
		return &wire.ServiceError{Code: wire.ServiceErrorCodeCallerRefused, Message: "caller binding no longer valid"}
	}
	return nil
}

func (r *leaseReceiver) caller() (Subject, *identity.Peer, error) {
	peer, err := r.call.Peer()
	if err != nil || peer == nil {
		return Subject{}, nil, &wire.ServiceError{Code: wire.ServiceErrorCodeCallerRefused, Message: "caller identity could not be rechecked"}
	}
	who, err := SubjectFromPeer(peer)
	if err != nil {
		return Subject{}, nil, &wire.ServiceError{Code: wire.ServiceErrorCodeCallerRefused, Message: "the caller's program could not be named"}
	}
	return who, peer, nil
}

// SubjectFromPeer names the caller as rights names a subject: an absolute
// image path or a package family, and a Windows SID or a POSIX uid. It is
// identity.SubjectOf at Bound.
func SubjectFromPeer(peer *identity.Peer) (Subject, error) {
	s, err := identity.SubjectOf(peer, Bound)
	if err != nil {
		return Subject{}, err
	}
	return Subject{Program: s.Program, Account: s.Account}, nil
}

// callerPeerKey carries the peer a lease call came from to the standing
// policy.
type callerPeerKey struct{}

// WithCallerPeer is ctx carrying the proven peer of the lease call a
// standing decision is made for.
func WithCallerPeer(ctx context.Context, peer *identity.Peer) context.Context {
	if peer == nil {
		return ctx
	}
	return context.WithValue(ctx, callerPeerKey{}, peer)
}

// CallerPeer is the peer WithCallerPeer put in ctx, or nil: a decision the
// book makes on its own, as a rights change's recheck, has none.
func CallerPeer(ctx context.Context) *identity.Peer {
	peer, _ := ctx.Value(callerPeerKey{}).(*identity.Peer)
	return peer
}

func (r *leaseReceiver) context() context.Context {
	if r.ctx == nil {
		return context.Background()
	}
	return r.ctx
}

func (r *leaseReceiver) Acquire(resource string, amount, waitMs int64) (wire.AcquireResult, error) {
	if err := r.recheck(); err != nil {
		return wire.AcquireResult{}, err
	}
	who, peer, err := r.caller()
	if err != nil {
		return wire.AcquireResult{}, err
	}
	if !r.waiting.take(recordCall, who) {
		return wire.AcquireResult{Outcome: wire.AcquireOutcomeUnavailable, Asked: []wire.YieldRecord{}}, nil
	}
	ctx := r.context()
	if r.call != nil {
		// Acquire waits for holders to yield. Tie that work to the caller's
		// connection so a cancelled wait does not continue to grant.
		ctx = r.call.WaitContext()
	}
	return r.book.Acquire(ctx, who, peer, resource, amount, waitMs), nil
}

func (r *leaseReceiver) AcquireRequest(request, resource string, amount, waitMs int64) (wire.AcquireResult, error) {
	if err := r.recheck(); err != nil {
		return wire.AcquireResult{}, err
	}
	who, peer, err := r.caller()
	if err != nil {
		return wire.AcquireResult{}, err
	}
	return r.book.acquireRequest(r.call.WaitContext(), who, peer, request, resource, amount, waitMs), nil
}

func (r *leaseReceiver) ObservePending(request string, revision, waitMs int64) (wire.PendingAcquire, error) {
	if err := r.recheck(); err != nil {
		return wire.PendingAcquire{Outcome: wire.PendingOutcomeForbidden}, nil
	}
	who, _, err := r.caller()
	if err != nil {
		return wire.PendingAcquire{Outcome: wire.PendingOutcomeForbidden}, nil
	}
	return r.book.observePending(r.call.WaitContext(), who, request, revision, waitMs, r.recheck), nil
}

// AcquireFree is the no-yield acquire (RES-L6). It asks nobody, so it
// waits for nobody either.
func (r *leaseReceiver) AcquireFree(resource string, amount int64) (wire.AcquireFreeResult, error) {
	if err := r.recheck(); err != nil {
		return wire.AcquireFreeResult{}, err
	}
	who, peer, err := r.caller()
	if err != nil {
		return wire.AcquireFreeResult{}, err
	}
	if !r.waiting.take(recordCall, who) {
		return wire.AcquireFreeResult{Outcome: wire.AcquireFreeOutcomeUnavailable, Asked: []wire.YieldRecord{}}, nil
	}
	return r.book.AcquireFree(r.context(), who, peer, resource, amount), nil
}

func (r *leaseReceiver) Renew(lease string) (wire.LeaseChangeResult, error) {
	if err := r.recheck(); err != nil {
		return wire.LeaseChangeResult{}, err
	}
	who, peer, err := r.caller()
	if err != nil {
		return wire.LeaseChangeResult{}, err
	}
	// The renewal's standing decision is about this caller, whose peer the
	// receiver proved, as the acquire's was (RES-L4).
	change := r.book.renew(WithCallerPeer(r.call.WaitContext(), peer), r.maintenanceSubject(who, peer, lease), lease)
	return wire.LeaseChangeResult{Outcome: wire.ResourceCallOutcomeOk, Change: &change}, nil
}

func (r *leaseReceiver) Release(lease string) (wire.LeaseChangeResult, error) {
	if err := r.recheck(); err != nil {
		return wire.LeaseChangeResult{}, err
	}
	who, peer, err := r.caller()
	if err != nil {
		return wire.LeaseChangeResult{}, err
	}
	change := r.book.releaseFor(r.context(), r.maintenanceSubject(who, peer, lease), lease)
	return wire.LeaseChangeResult{Outcome: wire.ResourceCallOutcomeOk, Change: &change}, nil
}

func (r *leaseReceiver) BindProcess(lease string, pid int64) (wire.ProcessBindResult, error) {
	if err := r.recheck(); err != nil {
		return wire.ProcessBindResult{}, err
	}
	who, peer, err := r.caller()
	if err != nil {
		return wire.ProcessBindResult{}, err
	}
	if !r.waiting.take(readingCall, who) {
		return wire.ProcessBindResult{Outcome: wire.ProcessBindOutcomeUnavailable}, nil
	}
	process, err := peer.Process.AtLeast(Bound.Process)
	if err != nil {
		return wire.ProcessBindResult{Outcome: wire.ProcessBindOutcomeUnverifiable}, nil
	}
	return r.book.bindProcess(r.context(), who, process, lease, pid, r.recheck), nil
}

func (r *leaseReceiver) Observe(cursor string, waitMs int64) (wire.ObserveResult, error) {
	if err := r.recheck(); err != nil {
		return wire.ObserveResult{}, err
	}
	who, _, err := r.caller()
	if err != nil {
		return wire.ObserveResult{}, err
	}
	if !validObserveWait(waitMs) {
		return wire.ObserveResult{Outcome: wire.ResourceCallOutcomeInvalid}, nil
	}
	appBusy := waitMs > 0 && !r.waiting.take(observeCall, who)
	if appBusy {
		waitMs = 0
	}
	// An observation waits on the caller's connection, not on the call's own
	// deadline: a holder that watches for thirty seconds is the contract's
	// wait, and the frame deadline is shorter than that.
	ctx := r.context()
	if r.call != nil {
		ctx = r.call.WaitContext()
	}
	if r.parked {
		// The parked wait ends on an event or when the caller's session
		// closes; the retained call owns any physical deadline.
		ctx = watch.WithParkedWait(ctx, time.Time{})
	}
	page, err := r.book.observeContext(ctx, who, cursor, waitMs, r.recheck)
	if err != nil {
		if errors.Is(err, errObserveBusy) {
			return wire.ObserveResult{Outcome: wire.ResourceCallOutcomeUnavailable}, nil
		}
		if refusal, ok := err.(*wire.ServiceError); ok && refusal.Code == wire.ServiceErrorCodeInvalidRequest {
			return wire.ObserveResult{Outcome: wire.ResourceCallOutcomeInvalid}, nil
		}
		return wire.ObserveResult{}, err
	}
	if appBusy && len(page.Requests) == 0 {
		r.waiting.reportObserveBusy()
		return wire.ObserveResult{Outcome: wire.ResourceCallOutcomeUnavailable}, nil
	}
	return wire.ObserveResult{Outcome: wire.ResourceCallOutcomeOk, Page: &page}, nil
}

func (r *leaseReceiver) Answer(request string, answer wire.YieldAnswer, reason string) (wire.AnswerCallResult, error) {
	if err := r.recheck(); err != nil {
		return wire.AnswerCallResult{}, err
	}
	if !answer.Known() {
		return wire.AnswerCallResult{Outcome: wire.ResourceCallOutcomeInvalid}, nil
	}
	who, _, err := r.caller()
	if err != nil {
		return wire.AnswerCallResult{}, err
	}
	recorded := r.book.Answer(who, request, answer, reason)
	return wire.AnswerCallResult{Outcome: wire.ResourceCallOutcomeOk, Answer: &recorded}, nil
}

// Label names what the caller's own lease holds (Book.Label). It is
// display only and rides on the caller owning the lease, as Renew does.
func (r *leaseReceiver) Label(lease, text string) (wire.LeaseChangeResult, error) {
	if err := r.recheck(); err != nil {
		return wire.LeaseChangeResult{}, err
	}
	who, peer, err := r.caller()
	if err != nil {
		return wire.LeaseChangeResult{}, err
	}
	who = r.maintenanceSubject(who, peer, lease)
	if !r.waiting.take(recordCall, who) {
		return wire.LeaseChangeResult{Outcome: wire.ResourceCallOutcomeUnavailable}, nil
	}
	change := r.book.label(r.context(), who, lease, text)
	return wire.LeaseChangeResult{Outcome: wire.ResourceCallOutcomeOk, Change: &change}, nil
}
