package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/openabstractions/abstraction-identity/listen"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
)

func TestPendingClientContractAliases(t *testing.T) {
	wireResult := wire.PendingAcquire{Outcome: wire.PendingOutcomeWaiting, Revision: 1}
	var result PendingAcquire = wireResult
	var outcome PendingOutcome = result.Outcome
	if outcome != PendingOutcomeWaiting || !slices.Equal(PendingOutcomeValues(), wire.PendingOutcomeValues()) {
		t.Fatalf("the client aliases changed the canonical pending result: %+v", result)
	}
}

func TestAcquireRequestFallsBackOnlyOnUnknownMethod(t *testing.T) {
	for _, code := range []wire.ServiceErrorCode{wire.ServiceErrorCodeUnknownMethod, wire.ServiceErrorCodeCallerRefused} {
		t.Run(string(code), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			methods := make(chan string, 3)
			client := oldLeaseClient(0, code, nil, methods)

			result, err := client.AcquireRequestContext(ctx, "legacy-request-key", "card:0", 1, 0)
			want := []string{"AcquireRequest"}
			if code == wire.ServiceErrorCodeUnknownMethod {
				if err != nil || result.Outcome != wire.AcquireOutcomeInsufficient {
					t.Fatalf("legacy acquire: %+v, %v", result, err)
				}
				observed, err := client.ObservePending(ctx, "legacy-request-key", 0, 0)
				if err != nil || observed != (wire.PendingAcquire{Outcome: wire.PendingOutcomeNone}) {
					t.Fatalf("legacy observation: %+v, %v", observed, err)
				}
				want = append(want, "Acquire", "ObservePending")
			} else {
				var failure *wire.ServiceError
				if !errors.As(err, &failure) || failure.Code != code {
					t.Fatalf("fallback masked the refusal: %+v, %v", result, err)
				}
			}
			if wireCalls := readLeaseMethods(methods); !slices.Equal(wireCalls, want) {
				t.Fatalf("methods %v, want %v", wireCalls, want)
			}
		})
	}
}

func TestPendingClientPreservesCallBudget(t *testing.T) {
	const wait = 30 * time.Second
	for _, test := range []struct {
		name      string
		timeout   time.Duration
		callerDue time.Duration
	}{
		{name: "absent"},
		{name: "configured", timeout: 10 * time.Second},
		{name: "caller-deadline", timeout: time.Second, callerDue: 5 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			if test.callerDue > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, test.callerDue)
				defer cancel()
			}
			methods := make(chan string, 3)
			var due []time.Time
			client := oldLeaseClient(test.timeout, wire.ServiceErrorCodeUnknownMethod, func(call context.Context) {
				deadline, _ := call.Deadline()
				due = append(due, deadline)
			}, methods)

			start := time.Now()
			result, err := client.AcquireRequestContext(ctx, "legacy-request-key", "card:0", 1, wait)
			if err != nil || result.Outcome != wire.AcquireOutcomeInsufficient {
				t.Fatalf("legacy acquire: %+v, %v", result, err)
			}
			observedStart := time.Now()
			observed, err := client.ObservePending(ctx, "legacy-request-key", 1, wait)
			finished := time.Now()
			if err != nil || observed != (wire.PendingAcquire{Outcome: wire.PendingOutcomeNone}) {
				t.Fatalf("legacy observation: %+v, %v", observed, err)
			}
			want := []string{"AcquireRequest", "Acquire", "ObservePending"}
			if wireCalls := readLeaseMethods(methods); !slices.Equal(wireCalls, want) || len(due) != len(want) {
				t.Fatalf("methods %v, deadlines %v, want %v", wireCalls, due, want)
			}
			if !due[0].Equal(due[1]) {
				t.Fatalf("fallback reset the original acquire deadline: %v", due[:2])
			}
			switch {
			case test.callerDue > 0:
				caller, _ := ctx.Deadline()
				if !due[0].Equal(caller) || !due[2].Equal(caller) {
					t.Fatalf("deadlines %v differ from caller deadline %v", due, caller)
				}
			case test.timeout > 0:
				if due[0].Before(start.Add(test.timeout)) || due[0].After(observedStart.Add(test.timeout)) ||
					due[2].Before(observedStart.Add(test.timeout)) || due[2].After(finished.Add(test.timeout)) {
					t.Fatalf("deadlines %v are outside the configured %v budget", due, test.timeout)
				}
			default:
				if !due[0].IsZero() || !due[2].IsZero() {
					t.Fatalf("a call without a budget gained deadlines: %v", due)
				}
			}
		})
	}
}

func TestPendingClientRejectsExpiredConfiguredBudget(t *testing.T) {
	client := NewWithTransport(listen.FrameClient{Timeout: -time.Second, Dialer: func(ctx context.Context, _ string) (net.Conn, error) {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Error("the dial inherited a live deadline from an expired configured budget")
			return nil, errors.New("unexpected live dial")
		}
		return nil, ctx.Err()
	}})
	if _, err := client.AcquireRequestContext(t.Context(), "legacy-request-key", "card:0", 1, time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire with expired budget: %v", err)
	}
	if _, err := client.ObservePending(t.Context(), "legacy-request-key", 1, time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("observation with expired budget: %v", err)
	}
}

func oldLeaseClient(timeout time.Duration, code wire.ServiceErrorCode, observeDial func(context.Context), methods chan<- string) *Client {
	return NewWithTransport(listen.FrameClient{Timeout: timeout, Dialer: func(ctx context.Context, _ string) (net.Conn, error) {
		if observeDial != nil {
			observeDial(ctx)
		}
		side, server := net.Pipe()
		go func() {
			defer server.Close()
			if deadline, ok := ctx.Deadline(); ok {
				if err := server.SetDeadline(deadline); err != nil {
					return
				}
			}
			frame, err := listen.ReadFrameFrom(server, 1<<20)
			if err != nil {
				return
			}
			_, method, err := wire.ServiceMethod(frame)
			if err != nil {
				return
			}
			methods <- method
			var reply string
			if method == "Acquire" {
				reply = `{"version":1,"service":"abstraction.resource/leases@1","method":"Acquire","ok":true,"payload":{"value":{"outcome":"insufficient","asked":[]}}}`
			} else {
				reply = fmt.Sprintf(`{"version":1,"service":"abstraction.resource/leases@1","method":%q,"ok":false,"payload":{"code":%q,"message":""}}`, method, code)
			}
			_ = listen.WriteFrameTo(server, []byte(reply), 1<<20)
		}()
		return side, nil
	}})
}

func readLeaseMethods(methods <-chan string) []string {
	var called []string
	for len(methods) != 0 {
		called = append(called, <-methods)
	}
	return called
}
