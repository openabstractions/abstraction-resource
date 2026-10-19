package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-rights/go/authorization/gate"
)

// ActionTableRead gates reading other programs' rows; ResourceAccount is the
// resource it is decided on (CONTRACT.md RES-T4).
const (
	ActionTableRead = "abstraction.resource/table.read"
	ResourceAccount = "account"
)

// actionNamespace is the namespace every resource action belongs to; the
// table and the lease book designate each Policy they install for it
// (RIGHTS-A7).
const actionNamespace = "abstraction.resource"

// tableCallBudget is how long one table call has to answer, and the margin a
// lease call keeps beyond the wait it was given.
const tableCallBudget = 10 * time.Second

// Bound is what this service requires of a caller before it will answer.
// Path is only ProofBound anywhere: Windows cannot verify the code a running
// process is executing, and Linux has no answer at all below 6.5. The table
// needs the caller's program for the own-rows rule, so a caller whose path is
// unknown is refused rather than answered with somebody else's rows.
var Bound = identity.Need{
	User:    identity.ProofKernel,
	Process: identity.ProofKernel,
	Path:    identity.ProofBound,
}

// Policy authorizes one table or lease operation for the rechecked bound
// caller. It is the rights gate: it must honor ctx and be safe for concurrent
// calls. Wrap ErrPolicyUnavailable when the decision cannot be obtained; every
// other error is a refusal, and a refused table read narrows the answer to the
// caller's own rows instead of ending it.
type Policy = gate.Gate

// ErrPolicyUnavailable distinguishes a failed decision lookup from refusal. A
// lookup that cannot answer is never a permit and never a narrowing: the
// caller is told the decision point is unavailable. A missing policy is such
// a lookup.
var ErrPolicyUnavailable = gate.ErrUnavailable

// A Host serves abstraction.resource/table@1, and the lease book beside it as
// abstraction.resource/leases@1, on one endpoint. The two are one endpoint
// because they are one answer seen twice: the table says who holds the
// resource, and the leases say who was granted it and who was asked to give it
// back. The Host limits concurrent record and reading calls so that those
// calls cannot occupy all of its framed call places.
type Host struct {
	listener      listen.Listener
	table         *Table
	ctx           context.Context
	cancel        context.CancelFunc
	wakeAdmission sync.Mutex
	wakeClosing   chan struct{}
	once          sync.Once
	workers       sync.WaitGroup
	leaseReports  leaseCheckReports
	lifecycle     sync.Mutex
	serving       bool
	policy        Policy
	book          *Book
	owner         string
	enforcer      func(context.Context, *identity.Peer, string, string) bool
	// OnError reports service errors. A handler retains its call places until
	// its own OnError call returns.
	OnError func(error)
	// OnStopped is called when admission stops. Assign it before Serve.
	OnStopped func()
}

// Listen binds the endpoint. Configure a policy before Serve; without one
// every read of the holders reads unavailable (RES-T4).
func Listen(endpoint string, table *Table) (*Host, error) {
	if table == nil {
		return nil, errors.New("resource table service: nil table")
	}
	if err := listen.CanEver(endpoint, Bound); err != nil {
		return nil, fmt.Errorf("resource table service cannot bind callers: %w", err)
	}
	l, err := listen.ListenFramed(endpoint, Bound)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Host{listener: listen.SessionsWithParkedWait(l, listen.SessionOptions{}), table: table,
		ctx: ctx, cancel: cancel, wakeClosing: make(chan struct{})}, nil
}

// EnablePolicy narrows other programs' rows to callers the policy authorizes.
// Configure it before Serve. The installed policy is designated for the
// resource namespace and refuses every action outside it (RIGHTS-A7).
func (h *Host) EnablePolicy(policy Policy) error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.serving || h.ctx.Err() != nil {
		return errors.New("resource table service: configure policy before Serve")
	}
	if policy == nil {
		return errors.New("resource table service: explicit policy required")
	}
	designated, err := gate.For(actionNamespace, policy)
	if err != nil {
		return fmt.Errorf("resource table service: %w", err)
	}
	h.policy = designated
	return nil
}

// EnableLeases serves the lease book on this endpoint beside the table.
// Configure it before Serve. Without one the endpoint answers table@1 alone,
// and a caller that names leases@1 reads unknown_service.
func (h *Host) EnableLeases(book *Book) error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.serving || h.closingWake() {
		return errors.New("resource table service: configure leases before Serve")
	}
	if book == nil {
		return errors.New("resource table service: explicit lease book required")
	}
	h.book = book
	return nil
}

// EnableEnforcer designates a native process for AcquireFor. Nil is never an
// implicit designation. Configure it before Serve, as with Rights DecideFor.
func (h *Host) EnableEnforcer(enforcer func(context.Context, *identity.Peer, string, string) bool) error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.serving || h.ctx.Err() != nil || enforcer == nil {
		return errors.New("resource: configure explicit enforcer before Serve")
	}
	me, err := identity.Self()
	if err != nil {
		return err
	}
	owner, err := me.Account()
	if err != nil {
		return err
	}
	h.owner, h.enforcer = owner, enforcer
	return nil
}

// Book is the lease book this host serves, or nil.
func (h *Host) Book() *Book {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	return h.book
}

func (h *Host) Close() error {
	var err error
	h.once.Do(func() {
		h.wakeAdmission.Lock()
		if h.wakeClosing != nil {
			close(h.wakeClosing)
		}
		h.wakeAdmission.Unlock()
		h.cancel()
		err = h.listener.Close()
	})
	return err
}

func (h *Host) closingWake() bool {
	select {
	case <-h.wakeClosing:
		return true
	default:
		return h.ctx.Err() != nil
	}
}

// Admission orders a read or a new answer against Close. Already admitted
// work remains counted by its batch and does not hold this lock while it reads.
func (h *Host) admitsBorrowerOperation() bool {
	if h == nil {
		return true
	}
	h.wakeAdmission.Lock()
	defer h.wakeAdmission.Unlock()
	return !h.closingWake()
}

// Serve runs the endpoint and joins its owned lease work before giving up
// the Book, including borrower requests admitted through direct Go calls.
func (h *Host) Serve(ctx context.Context) error {
	h.lifecycle.Lock()
	if h.serving {
		h.lifecycle.Unlock()
		return errors.New("resource table service: host already served")
	}
	h.serving = true
	policy, book, owner, enforcer := h.policy, h.book, h.owner, h.enforcer
	h.lifecycle.Unlock()
	//unchecked: Close is idempotent (sync.Once); this async cancellation callback has no caller to report the error to
	stop := context.AfterFunc(ctx, func() { _ = h.Close() })
	defer stop()
	var ownsWake bool
	defer func() {
		h.workers.Wait()
		if ownsWake {
			book.finishWakeHost(h)
		} else {
			h.leaseReports.wait()
		}
	}()
	defer func() {
		if h.OnStopped != nil {
			h.OnStopped()
		}
	}()
	defer h.Close()
	if h.closingWake() || ctx.Err() != nil {
		return nil
	}
	// A lease nobody renews ends at its renew_by (CONTRACT.md RES-L4), and
	// the same moment decides every remaining lease again (RES-L7). The host
	// is what notices, so an ended lease stops standing between the next
	// asker and the bytes even while nobody calls.
	report := func(err error) {
		h.leaseReports.add(h.OnError, err)
	}
	if book != nil {
		if err := book.startWakeHost(h); err != nil {
			if h.closingWake() || ctx.Err() != nil {
				return nil
			}
			return err
		}
		ownsWake = true
		book.saveShortenedRestoredDeadlines()
		if book.standing != nil {
			h.workers.Add(1)
			go func() {
				defer h.workers.Done()
				if err := book.recheckChecked(h.ctx); err != nil && h.ctx.Err() == nil {
					report(err)
				}
			}()
		}
		h.workers.Add(1)
		go func() {
			defer h.workers.Done()
			book.followExpiry(h.ctx, report, nil)
		}()
	}
	slots := listen.NewCallAdmission(64)
	places := newLeaseCallPlaces(report)
	for {
		conn, err := h.listener.Accept()
		if err != nil {
			if h.closingWake() || ctx.Err() != nil {
				return nil
			}
			return err
		}
		if h.closingWake() || ctx.Err() != nil {
			//unchecked: the Host is closing and cannot admit the accepted connection
			_ = conn.Close()
			return nil
		}
		release, admitted := slots.Take(conn)
		if !admitted {
			continue
		}
		h.workers.Add(1)
		go func() {
			defer h.workers.Done()
			defer release()
			defer conn.Close()
			requestCtx, cancel := context.WithCancel(h.ctx)
			defer cancel()
			call, err := listen.ReceiveFramed(requestCtx, conn, Bound, 1<<20)
			if call != nil {
				defer call.Close()
			}
			if err == nil {
				// Every rights check of this call runs until the caller's
				// timeout_ms or its hang-up.
				callCtx, callDone := wire.CallContext(listen.DispatchContext(requestCtx, call), call.Frame)
				defer callDone()
				waiting := leaseCall{places: places}
				defer waiting.done()
				services := []wire.ServedService{&wire.TableDispatcher{Handler: &receiver{table: h.table, call: call, policy: policy, ctx: callCtx, waiting: &waiting}}}
				var leases *wire.LeasesDispatcher
				if book != nil {
					leases = &wire.LeasesDispatcher{Handler: &leaseReceiver{book: book, call: call, ctx: callCtx, owner: owner, enforcer: enforcer, waiting: &waiting}}
					// A parked Observe (IPC-A5) waits on the caller's kept
					// session with no end of its own (WATCH-W5).
					// It waits under the call's dispatch context, which carries
					// the call, so the observation gate sees its charge.
					leases.ParkedObserve = func(ctx context.Context, timeoutMs *int64) (wire.Leases, error) {
						if _, err := call.AdmitParkedWait(ctx, timeoutMs, 0); err != nil {
							return nil, err
						}
						return &leaseReceiver{book: book, call: call, ctx: ctx, owner: owner, enforcer: enforcer, waiting: &waiting, parked: true}, nil
					}
					services = append(services, leases)
				}
				var response []byte
				if _, _, parked, perr := wire.ParkedServiceMethod(call.Frame); perr == nil && parked && leases != nil {
					response, err = leases.ExchangeFrameContext(listen.DispatchContext(requestCtx, call), call.Frame)
				} else {
					response, err = wire.ServeEndpointContext(listen.CallContext(call), call.Frame, "openabstractions", "", services...)
				}
				if err == nil {
					err = call.Reply(response)
				}
			}
			if err != nil && h.OnError != nil && h.ctx.Err() == nil {
				h.OnError(err)
			}
		}()
	}
}

// receiver is one call. It rechecks the binding, decides, and narrows.
type receiver struct {
	table   *Table
	call    *listen.FramedCall
	policy  Policy
	ctx     context.Context
	waiting *leaseCall
}

func (r *receiver) Resources() (wire.ResourcesResult, error) {
	if err := r.recheck(); err != nil {
		return wire.ResourcesResult{}, err
	}
	ok, err := r.takeRead()
	if err != nil {
		return wire.ResourcesResult{}, err
	}
	if !ok {
		return wire.ResourcesResult{Outcome: wire.ResourceCallOutcomeUnavailable}, nil
	}
	list, err := r.table.Resources()
	if err != nil {
		return wire.ResourcesResult{}, err
	}
	return wire.ResourcesResult{Outcome: wire.ResourceCallOutcomeOk, List: &list}, nil
}

// Holders answers with every row the caller may read. A caller the policy
// permits reads the machine's table; a caller it refuses reads the rows of its
// own program and nothing else, which is the rule the table exists to keep
// (CONTRACT.md RES-T4). capacity, held and observed describe the machine and
// are the same for both: they name no program.
func (r *receiver) Holders(resource string, fresh bool) (wire.HoldersResult, error) {
	if err := r.recheck(); err != nil {
		return wire.HoldersResult{}, err
	}
	ok, err := r.takeRead()
	if err != nil {
		return wire.HoldersResult{}, err
	}
	if !ok {
		return wire.HoldersResult{Outcome: wire.ResourceCallOutcomeUnavailable}, nil
	}
	if resource == "" {
		return wire.HoldersResult{Outcome: wire.ResourceCallOutcomeInvalid}, nil
	}
	narrow := false
	if err := r.authorize(ActionTableRead, ResourceAccount); err != nil {
		var refusal *wire.ServiceError
		if errors.As(err, &refusal) && refusal.Code != wire.ServiceErrorCodeForbidden {
			if refusal.Code == wire.ServiceErrorCodePolicyUnavailable {
				return wire.HoldersResult{Outcome: wire.ResourceCallOutcomeUnavailable}, nil
			}
			return wire.HoldersResult{}, err
		}
		narrow = true
	}
	state, err := r.table.Holders(resource, fresh)
	if err != nil {
		return wire.HoldersResult{}, &wire.ServiceError{Code: wire.ServiceErrorCodeInternal, Message: err.Error()}
	}
	if !narrow {
		return wire.HoldersResult{Outcome: wire.ResourceCallOutcomeOk, State: &state}, nil
	}
	program, image, err := r.programs()
	if err != nil {
		return wire.HoldersResult{}, err
	}
	state.Holders = own(state.Holders, program, image)
	return wire.HoldersResult{Outcome: wire.ResourceCallOutcomeOk, State: &state}, nil
}

func (r *receiver) takeRead() (bool, error) {
	peer, err := r.peer()
	if err != nil {
		return false, err
	}
	who, err := SubjectFromPeer(peer)
	if err != nil {
		return false, &wire.ServiceError{Code: wire.ServiceErrorCodeCallerRefused, Message: "the caller's program could not be named"}
	}
	return r.waiting.take(readingCall, who), nil
}

// own keeps claims named for the caller's subject, instrument rows named
// for its bound image, and the rows the book credits to one of the caller's
// own leases, such as a bound child's (RES-T1). Windows may report a short
// DOS path for that image. An empty image keeps the claims and their
// leases' rows.
func own(rows []wire.Holder, program, image string) []wire.Holder {
	mine := func(row wire.Holder) bool {
		return identity.SameSubjectProgram(row.Program, program) || (image != "" && filepath.IsAbs(row.Program) &&
			identity.SameSubjectProgram(row.Program, image))
	}
	leases := map[string]bool{}
	for _, row := range rows {
		if row.Evidence == wire.EvidenceClaimed && row.Lease != "" && mine(row) {
			leases[row.Lease] = true
		}
	}
	out := []wire.Holder{}
	for _, row := range rows {
		if mine(row) || (row.Lease != "" && leases[row.Lease]) {
			out = append(out, row)
		}
	}
	return out
}

// programs returns the caller's rights subject and its bound image path
// (callerPrograms).
func (r *receiver) programs() (string, string, error) {
	peer, err := r.peer()
	if err != nil {
		return "", "", err
	}
	return callerPrograms(peer)
}

// callerPrograms returns a caller's rights subject and its bound image path. A
// packaged caller uses its package family as the subject, while an instrument
// still names its process by image path. A process inside an OA box is its
// box (identity ID-O1) and has no image: an instrument row of the same image
// belongs to whatever else runs it, inside another box or outside every box.
func callerPrograms(peer *identity.Peer) (string, string, error) {
	program, err := identity.SubjectProgram(peer, identity.ProofBound)
	if err != nil {
		return "", "", &wire.ServiceError{Code: wire.ServiceErrorCodeCallerRefused, Message: "the caller's program could not be named"}
	}
	if subject, ok := identity.BoxSubjectOf(peer); ok {
		return subject, "", nil
	}
	path, err := peer.Path.AtLeast(Bound.Path)
	if err != nil {
		return "", "", &wire.ServiceError{Code: wire.ServiceErrorCodeCallerRefused, Message: "the caller's image could not be named"}
	}
	return program, identity.CanonicalProgramPath(filepath.Clean(path)), nil
}

func (r *receiver) peer() (*identity.Peer, error) {
	if r.call == nil {
		return nil, &wire.ServiceError{Code: wire.ServiceErrorCodeCallerRefused, Message: "caller is not bound"}
	}
	peer, err := r.call.Peer()
	if err != nil {
		return nil, &wire.ServiceError{Code: wire.ServiceErrorCodeCallerRefused, Message: "caller identity could not be rechecked"}
	}
	return peer, nil
}

func (r *receiver) recheck() error {
	if r.call == nil {
		return &wire.ServiceError{Code: wire.ServiceErrorCodeCallerRefused, Message: "caller is not bound"}
	}
	if err := r.call.Recheck(); err != nil {
		return &wire.ServiceError{Code: wire.ServiceErrorCodeCallerRefused, Message: "caller binding no longer valid"}
	}
	return nil
}

// authorize applies the configured policy to one operation. Without a policy
// the decision is unavailable, never a permit.
func (r *receiver) authorize(action, resource string) error {
	ctx := r.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	peer, err := r.peer()
	if err != nil {
		return err
	}
	err = r.policy.Check(ctx, peer, action, resource)
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrPolicyUnavailable) {
		return &wire.ServiceError{Code: wire.ServiceErrorCodePolicyUnavailable, Message: "resource table policy decision unavailable"}
	}
	return &wire.ServiceError{Code: wire.ServiceErrorCodeForbidden, Message: "reading other programs' rows is not permitted"}
}
