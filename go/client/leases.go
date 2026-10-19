package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openabstractions/abstraction-identity/listen"

	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	rights "github.com/openabstractions/abstraction-rights/go/abstraction/rights/api"
)

// The rights rules a caller of this client needs. Hold is decided on the
// resource asked for; Yield is the service's own rule on a lease holder's
// program, the person's switch for that app's leases.
const (
	ActionHold  = "abstraction.resource/hold"
	ActionYield = "abstraction.resource/yield"
)

// ResourceAwake is the wake hold, a lease like any other.
const ResourceAwake = "awake"

// Acquire asks for amount bytes of resource for this program, waiting up to
// wait for holders to yield. It returns the typed outcome and every holder the
// service asked, whatever the outcome.
func (c *Client) Acquire(resource string, amount int64, wait time.Duration) (AcquireResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait+listen.DefaultFrameTimeout)
	defer cancel()
	return c.AcquireContext(ctx, resource, amount, wait)
}

// AcquireContext uses ctx only for this operation. ctx must outlast wait.
func (c *Client) AcquireContext(ctx context.Context, resource string, amount int64, wait time.Duration) (AcquireResult, error) {
	if err := ctx.Err(); err != nil {
		return AcquireResult{}, err
	}
	return c.leases(ctx, wait+listen.DefaultFrameTimeout).Acquire(resource, amount, wait.Milliseconds())
}

// AcquireRequestContext lets this subject observe its pending acquire using
// request. An explicit unknown-method reply retries with the original Acquire
// on the same binding and within the original caller budget.
func (c *Client) AcquireRequestContext(ctx context.Context, request, resource string, amount int64, wait time.Duration) (AcquireResult, error) {
	if err := ctx.Err(); err != nil {
		return AcquireResult{}, err
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && c.transport.Timeout != 0 {
		// The fallback shares the caller's configured budget with the first call.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.transport.Timeout)
		defer cancel()
	}
	binding := c.leaseBinding(ctx, c.transport)
	reply, err := binding.AcquireRequest(request, resource, amount, wait.Milliseconds())
	if isUnknownLeaseMethod(err) {
		return binding.Acquire(resource, amount, wait.Milliseconds())
	}
	return reply, err
}

// maxObserveWait is ObservePending's largest wait_ms.
const maxObserveWait = 30 * time.Second

// AcquireWatched is Acquire under a fresh request key that reports the
// wait's word as it changes: onWord receives card:held_by:another-app while
// another app's yield is awaited and "" once the acquire returns, so the
// word clears with the grant. The word arrives through
// ObservePending's change events, with no polling interval. An older
// runtime falls back to Acquire and reports no word. onWord runs on one
// goroutine at a time and before AcquireWatched returns.
func (c *Client) AcquireWatched(ctx context.Context, resource string, amount int64, wait time.Duration, onWord func(string)) (AcquireResult, error) {
	if err := ctx.Err(); err != nil {
		return AcquireResult{}, err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return AcquireResult{}, err
	}
	request := "acquire-" + hex.EncodeToString(raw[:])
	if _, ok := ctx.Deadline(); !ok {
		// Acquire's own budget: the wait and one frame.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wait+listen.DefaultFrameTimeout)
		defer cancel()
	}
	observe, stop := context.WithCancel(ctx)
	var mu sync.Mutex
	last := ""
	report := func(word string) {
		mu.Lock()
		defer mu.Unlock()
		if word != last && onWord != nil {
			last = word
			onWord(word)
		}
	}
	var following sync.WaitGroup
	following.Add(1)
	go func() {
		defer following.Done()
		c.followPending(observe, request, min(max(wait, time.Millisecond), maxObserveWait), report)
	}()
	result, err := c.AcquireRequestContext(ctx, request, resource, amount, wait)
	stop()
	following.Wait()
	report("")
	return result, err
}

// followPending reports request's word until the request ends, the
// runtime has no such request, or ctx ends. It starts at revision 1, so the
// first observation parks until the request begins.
func (c *Client) followPending(ctx context.Context, request string, wait time.Duration, report func(string)) {
	for revision := int64(1); ctx.Err() == nil; {
		// The frame's budget covers the observation's own wait; an older
		// runtime's unknown_method error ends the following.
		reading, err := c.leases(ctx, wait+listen.DefaultFrameTimeout).ObservePending(request, revision, wait.Milliseconds())
		if err != nil || ctx.Err() != nil || reading.Outcome != wire.PendingOutcomeWaiting {
			return
		}
		report(reading.Word)
		revision = reading.Revision
	}
}

// ObservePending reads this subject's pending request. A runtime that does
// not yet support request correlation has no pending request to report.
func (c *Client) ObservePending(ctx context.Context, request string, revision int64, wait time.Duration) (wire.PendingAcquire, error) {
	if err := ctx.Err(); err != nil {
		return wire.PendingAcquire{}, err
	}
	reply, err := c.leaseBinding(ctx, c.transport).ObservePending(request, revision, wait.Milliseconds())
	if isUnknownLeaseMethod(err) {
		return wire.PendingAcquire{Outcome: wire.PendingOutcomeNone}, nil
	}
	return reply, err
}

func isUnknownLeaseMethod(err error) bool {
	var failure *wire.ServiceError
	return errors.As(err, &failure) && failure.Code == wire.ServiceErrorCodeUnknownMethod
}

// AcquireForContext delegates admission to the receiving service's designated
// enforcer gate. The subject is an assertion, never client-side authority.
func (c *Client) AcquireForContext(ctx context.Context, subject rights.Subject, resource string, amount int64, wait time.Duration) (AcquireResult, error) {
	if err := ctx.Err(); err != nil {
		return AcquireResult{}, err
	}
	return c.leases(ctx, wait+listen.DefaultFrameTimeout).AcquireFor(subject, resource, amount, wait.Milliseconds())
}

// AcquireFree asks for amount bytes of resource for this program only from
// what is free now. It never asks a holder to yield: a resource others hold
// reads held.
func (c *Client) AcquireFree(resource string, amount int64) (AcquireFreeResult, error) {
	return c.AcquireFreeContext(context.Background(), resource, amount)
}

// AcquireFreeContext uses ctx only for this operation.
func (c *Client) AcquireFreeContext(ctx context.Context, resource string, amount int64) (AcquireFreeResult, error) {
	if err := ctx.Err(); err != nil {
		return AcquireFreeResult{}, err
	}
	return c.leases(ctx, listen.DefaultFrameTimeout).AcquireFree(resource, amount)
}

// Renew extends this program's own lease.
func (c *Client) Renew(lease string) (LeaseChange, error) {
	return c.RenewContext(context.Background(), lease)
}

// RenewContext uses ctx only for this operation.
func (c *Client) RenewContext(ctx context.Context, lease string) (LeaseChange, error) {
	if err := ctx.Err(); err != nil {
		return LeaseChange{}, err
	}
	reply, err := c.leases(ctx, 0).Renew(lease)
	if err != nil {
		return LeaseChange{}, err
	}
	if err := callResultError("Renew", reply.Outcome); err != nil {
		return LeaseChange{}, err
	}
	return *reply.Change, nil
}

// Release ends this program's own lease now.
func (c *Client) Release(lease string) (LeaseChange, error) {
	return c.ReleaseContext(context.Background(), lease)
}

// ReleaseContext uses ctx only for this operation.
func (c *Client) ReleaseContext(ctx context.Context, lease string) (LeaseChange, error) {
	if err := ctx.Err(); err != nil {
		return LeaseChange{}, err
	}
	reply, err := c.leases(ctx, 0).Release(lease)
	if err != nil {
		return LeaseChange{}, err
	}
	if err := callResultError("Release", reply.Outcome); err != nil {
		return LeaseChange{}, err
	}
	return *reply.Change, nil
}

// Label names what this program's own lease holds, as app: model, for a
// person reading the machine's memory. text is one line of at most 200
// bytes; empty clears it. It carries no authority.
func (c *Client) Label(lease, text string) (LeaseChange, error) {
	return c.LabelContext(context.Background(), lease, text)
}

// LabelContext uses ctx only for this operation.
func (c *Client) LabelContext(ctx context.Context, lease, text string) (LeaseChange, error) {
	if err := ctx.Err(); err != nil {
		return LeaseChange{}, err
	}
	reply, err := c.leases(ctx, 0).Label(lease, text)
	if err != nil {
		return LeaseChange{}, err
	}
	if err := callResultError("Label", reply.Outcome); err != nil {
		return LeaseChange{}, err
	}
	return *reply.Change, nil
}

// BindProcess asks the lease book to credit this caller's directly spawned
// process against its own admission reservation. A non-bound outcome keeps
// conservative accounting; it does not revoke the lease.
func (c *Client) BindProcess(lease string, pid int) (ProcessBindResult, error) {
	return c.BindProcessContext(context.Background(), lease, pid)
}

func (c *Client) BindProcessContext(ctx context.Context, lease string, pid int) (ProcessBindResult, error) {
	if err := ctx.Err(); err != nil {
		return ProcessBindResult{}, err
	}
	return c.leases(ctx, 0).BindProcess(lease, int64(pid))
}

// RevokedReason is the reason of a yield request that tells a holder the
// service ended its lease that lives with a process. The lease is
// already gone; the holder's answer removes the request.
const RevokedReason = "abstraction.resource/revoked"

// The causes of an explicit unload,
// the words of resource.thrift yield_causes: ReasonPersonUnload is an
// operator program's, the person's own click, and holds back new
// admissions until the stop; ReasonAppUnload is any other caller's and
// holds back nothing.
const (
	ReasonPersonUnload = "unload:person"
	ReasonAppUnload    = "unload:app"
)

// UnloadReason is the reason of an explicit unload's yield request: its
// cause, one space, then the asker's program as rights names it.
func UnloadReason(person bool, program string) string {
	if person {
		return ReasonPersonUnload + " " + program
	}
	return ReasonAppUnload + " " + program
}

// ParseUnloadReason is the one reader of a yield request's reason. It
// splits at the first space, since program paths hold spaces. A first
// word outside yield_causes makes the whole reason a program: an Acquire's
// yield request, ok false.
func ParseUnloadReason(reason string) (cause, program string, ok bool) {
	cause, program, ok = strings.Cut(reason, " ")
	if !ok || program == "" || !slices.Contains(wire.YieldCauses, cause) {
		return "", "", false
	}
	return cause, program, true
}

// ObserveWait is the longest wait Observe sends (wait_ms 30000). An Observe
// with this wait parks on a local service that offers it: it ends
// when a yield request arrives or ctx ends, with no wait of its own.
const ObserveWait = 30 * time.Second

// Observe reads the yield requests addressed to this program since cursor,
// waiting up to wait for one. With ObserveWait it parks where the service
// offers parked waits, and otherwise waits ObserveWait.
func (c *Client) Observe(ctx context.Context, cursor string, wait time.Duration) (YieldPage, error) {
	if err := ctx.Err(); err != nil {
		return YieldPage{}, err
	}
	var reply wire.ObserveResult
	var err error
	if wait == ObserveWait && c.initErr == nil {
		reply, err = c.observeParked(ctx, cursor, wait)
	} else {
		reply, err = c.leases(ctx, wait+listen.DefaultFrameTimeout).Observe(cursor, wait.Milliseconds())
	}
	if err != nil {
		return YieldPage{}, err
	}
	if err := callResultError("Observe", reply.Outcome); err != nil {
		return YieldPage{}, err
	}
	return *reply.Page, nil
}

// Answer records this program's answer to one yield request. yielded is
// confirmed against the instrument before the asker is told.
func (c *Client) Answer(ctx context.Context, request string, answer YieldAnswer, reason string) (AnswerResult, error) {
	if err := ctx.Err(); err != nil {
		return AnswerResult{}, err
	}
	reply, err := c.leases(ctx, 0).Answer(request, answer, reason)
	if err != nil {
		return AnswerResult{}, err
	}
	if err := callResultError("Answer", reply.Outcome); err != nil {
		return AnswerResult{}, err
	}
	return *reply.Answer, nil
}

// AddBorrower records that borrowerLease, a lease borrowerProgram holds as
// rights names it, uses memory this program's own lease holding holds.
// The outcome is in the result.
func (c *Client) AddBorrower(ctx context.Context, holding, borrowerLease, borrowerProgram string) (GroupChangeResult, error) {
	if err := ctx.Err(); err != nil {
		return GroupChangeResult{}, err
	}
	return c.leases(ctx, 0).AddBorrower(holding, borrowerLease, borrowerProgram)
}

// RemoveBorrower ends that record; a lease that is no member reads applied.
func (c *Client) RemoveBorrower(ctx context.Context, holding, borrowerLease string) (GroupChangeResult, error) {
	if err := ctx.Err(); err != nil {
		return GroupChangeResult{}, err
	}
	return c.leases(ctx, 0).RemoveBorrower(holding, borrowerLease)
}

// YieldBorrowers asks every borrower of this program's holding to yield its
// lease, with reason in the record. It returns once every request is put.
func (c *Client) YieldBorrowers(ctx context.Context, holding, reason string) (GroupChangeResult, error) {
	if err := ctx.Err(); err != nil {
		return GroupChangeResult{}, err
	}
	return c.leases(ctx, 0).YieldBorrowers(holding, reason)
}

// observeParked sends one Observe of wait on its own kept session, which
// parks it when the service's hello offers parked waits. A service that
// keeps no session answers the same Observe on an ordinary call.
func (c *Client) observeParked(ctx context.Context, cursor string, wait time.Duration) (wire.ObserveResult, error) {
	transport := c.transport
	transport.Timeout = max(transport.Timeout, wait+listen.DefaultFrameTimeout)
	session, err := transport.OpenSession(ctx)
	if errors.Is(err, listen.ErrNoSession) || errors.Is(err, listen.ErrServerUntrusted) {
		return c.leaseBinding(ctx, transport).Observe(cursor, wait.Milliseconds())
	}
	if err != nil {
		return wire.ObserveResult{}, err
	}
	defer session.Close()
	return wire.NewLeasesClient(session).WithContext(ctx).Observe(cursor, wait.Milliseconds())
}

// leases binds one lease call, widening the transport's own waiting limit to
// the wait the call was given.
func (c *Client) leases(ctx context.Context, budget time.Duration) *wire.LeasesClient {
	transport := c.transport
	if budget > transport.Timeout {
		transport.Timeout = budget
	}
	return c.leaseBinding(ctx, transport)
}

func (c *Client) leaseBinding(ctx context.Context, transport listen.FrameClient) *wire.LeasesClient {
	if c.initErr != nil {
		return wire.NewLeasesClient(endpointFailure{c.initErr})
	}
	return wire.NewLeasesClient(transport.WithContext(ctx))
}

type endpointFailure struct{ err error }

func (f endpointFailure) ExchangeFrame([]byte) ([]byte, error) { return nil, f.err }
func (f endpointFailure) WriteFrame([]byte) error              { return f.err }
