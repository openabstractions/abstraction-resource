// Package wake ties an application's wake request to the resource service's lease.
package wake

import (
	"context"
	"errors"
	"fmt"
	"github.com/openabstractions/abstraction-facade/go-core/bootstrap"
	"github.com/openabstractions/abstraction-identity/listen"
	"os"
	"sync"
	"time"

	res "github.com/openabstractions/abstraction-resource/go/client"
	rights "github.com/openabstractions/abstraction-rights/go/abstraction/rights/api"
)

// Leases is the generated resource client's wake operations.
type Leases interface {
	AcquireContext(context.Context, string, int64, time.Duration) (res.AcquireResult, error)
	RenewContext(context.Context, string) (res.LeaseChange, error)
	ReleaseContext(context.Context, string) (res.LeaseChange, error)
}

// runtimeLeases binds the lease service at the endpoint the runtime that
// started this process names (ABSTRACTION_RESOURCE_ENDPOINT, facade FAC-R8),
// else the installed runtime's. An installation that names none is the error.
func runtimeLeases() (*res.Client, error) {
	endpoint := os.Getenv("ABSTRACTION_RESOURCE_ENDPOINT")
	if endpoint == "" {
		var err error
		if endpoint, err = bootstrap.InstalledEndpoint("resource-table-v1"); err != nil {
			return nil, fmt.Errorf("wake: the resource service's endpoint: %w", err)
		}
	}
	return res.NewWithTransport(listen.FrameClient{Endpoint: endpoint}), nil
}

// ErrNotPermitted is the refusal of a program that may not keep the machine awake.
var ErrNotPermitted = errors.New("not permitted to keep the machine awake")

// ErrRefused is a resource service's answer that holds no lease.
var ErrRefused = errors.New("the resource service holds no awake lease")

// labeler is a lease client that labels a lease for the person.
type labeler interface {
	LabelContext(context.Context, string, string) (res.LeaseChange, error)
}

// Holder adapts resource leases to a job's lifetime. The service authenticates
// this process; who and why label the lease the person sees.
type Holder struct {
	Client Leases
	// Subject is supplied by a designated enforcer from its authenticated receipt.
	// Nil keeps direct caller admission. The service supplies all authority.
	Subject *rights.Subject
}

// Hold keeps the machine awake for who's why until the lease is released.
// The lease client's default call budget bounds the acquire (abstraction-ipc
// IPC-D1); HoldContext takes the caller's context instead.
func (h Holder) Hold(who, why string) (*lease, error) {
	return h.HoldContext(context.Background(), who, why)
}

// HoldContext is Hold within ctx, the caller's context, which bounds the
// acquire and the label. The lease lives until Release.
func (h Holder) HoldContext(ctx context.Context, who, why string) (*lease, error) {
	c := h.Client
	if c == nil {
		client, err := runtimeLeases()
		if err != nil {
			return nil, err
		}
		c = client
	}
	var result res.AcquireResult
	var err error
	if h.Subject == nil {
		result, err = c.AcquireContext(ctx, res.ResourceAwake, 0, 0)
	} else if delegated, ok := c.(interface {
		AcquireForContext(context.Context, rights.Subject, string, int64, time.Duration) (res.AcquireResult, error)
	}); ok {
		result, err = delegated.AcquireForContext(ctx, *h.Subject, res.ResourceAwake, 0, 0)
	} else {
		err = fmt.Errorf("resource client cannot acquire for the authenticated owner")
	}
	if err != nil {
		return nil, err
	}
	if result.Outcome == res.AcquireOutcomeNotPermitted {
		return nil, fmt.Errorf("wake for %s: %w", why, ErrNotPermitted)
	}
	if result.Outcome != res.AcquireOutcomeAcquired || result.Lease == nil || result.Lease.ID == "" {
		return nil, fmt.Errorf("wake for %s: %w: %s", why, ErrRefused, result.Outcome)
	}
	if l, ok := c.(labeler); ok && (who != "" || why != "") {
		// The label is display data: a lease it could not label stays held.
		//unchecked: a refused or failed label leaves the lease held and unnamed; the person still sees the holding program
		_, _ = l.LabelContext(ctx, result.Lease.ID, label(who, why))
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &lease{client: c, id: result.Lease.ID, cancel: cancel, done: make(chan struct{})}
	go l.follow(ctx, result.Lease.RenewBy)
	return l, nil
}

// label is the lease's text for the person: who, and why after it.
func label(who, why string) string {
	switch {
	case who == "":
		return why
	case why == "":
		return who
	}
	return who + ": " + why
}

type lease struct {
	client Leases
	id     string
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
	err    error
}

func (l *lease) Done() <-chan struct{} { return l.done }
func (l *lease) Release() error {
	l.once.Do(l.cancel)
	<-l.done
	return l.err
}

func (l *lease) follow(ctx context.Context, renewBy string) {
	defer close(l.done)
	defer func() {
		// The release ends at its reply or the connection's close (IPC-D1).
		_, l.err = l.client.ReleaseContext(context.Background(), l.id)
	}()
	for {
		until, err := time.Parse(time.RFC3339Nano, renewBy)
		if err != nil || !until.After(time.Now()) {
			return
		}
		timer := time.NewTimer(time.Until(until) / 3)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		call, cancel := context.WithDeadline(ctx, until)
		change, err := l.client.RenewContext(call, l.id)
		cancel()
		if err != nil || !change.Applied || change.Lease == nil {
			return
		}
		renewBy = change.Lease.RenewBy
	}
}
