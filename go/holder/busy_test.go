package holder

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	res "github.com/openabstractions/abstraction-resource/go/client"
	"github.com/openabstractions/abstraction-resource/go/instrument"
	"github.com/openabstractions/abstraction-resource/go/service"
)

// countingProvider is a provider that hands each Acquire result to the
// test as it returns, while the test's buffer has room.
type countingProvider struct {
	*provider
	results chan res.AcquireResult
}

func (p *countingProvider) Acquire(resource string, amount int64, wait time.Duration) (res.AcquireResult, error) {
	result, err := p.provider.Acquire(resource, amount, wait)
	select {
	case p.results <- result:
	default:
	}
	return result, err
}

// A holder whose component is in use refuses the yield with busy:request,
// and the asker reads that word in asked. The asker's Ensure asks again
// after each such refusal for as long as its context lasts, with no count of
// its own, and fails holders_refused once its context ends (RES-L3).
func TestBusyRefusalIsAskedAgainUntilTheCallerEnds(t *testing.T) {
	m := newMachine(t, 100*g)
	var size atomic.Int64
	var turns atomic.Int32
	chat, err := New(Options{Leases: &provider{m: m, who: service.Subject{Program: chatProgram, Account: arbitrationAccount}},
		Resource: instrument.Card0, Idle: time.Hour, Wait: 20 * time.Second, YieldWait: 50 * time.Millisecond,
		Active: func(string) bool { return turns.Load() > 0 }})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(t.Context())
	go chat.Run(runCtx)
	t.Cleanup(func() { stop(); chat.Close() })
	asks := &countingProvider{provider: &provider{m: m, who: service.Subject{Program: picturesProgram, Account: arbitrationAccount}},
		results: make(chan res.AcquireResult, 64)}
	pictures, err := New(Options{Leases: asks, Resource: instrument.Card0, Idle: time.Hour, Wait: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pictures.Close)
	if err := chat.Ensure(t.Context(), "chat", chatLoad(m, &size)); err != nil {
		t.Fatal(err)
	}
	turns.Add(1) // the turn never ends during this test

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- pictures.Ensure(ctx, "picture", pictureLoad(m)) }()

	// More busy answers than the ten re-asks the holder used to stop at.
	const busyAnswers = 12
	for i := range busyAnswers {
		select {
		case result := <-asks.results:
			if result.Outcome != res.AcquireOutcomeHoldersRefused || len(result.Asked) != 1 ||
				result.Asked[0].Answer != answerBusyRequest {
				t.Fatalf("ask %d: %s %+v, want holders_refused with one %q", i+1, result.Outcome, result.Asked, answerBusyRequest)
			}
		case err := <-done:
			t.Fatalf("picture load ended after %d busy answers while its caller waited: %v", i, err)
		case <-time.After(eventWait(t)):
			t.Fatalf("no answer to ask %d", i+1)
		}
	}
	cancel()
	select {
	case err := <-done:
		var failure *Failure
		if !errors.As(err, &failure) || failure.Stage != StageAcquire || failure.Result.Outcome != res.AcquireOutcomeHoldersRefused {
			t.Fatalf("picture load after its caller ended: %v, want an acquire failure reading holders_refused", err)
		}
	case <-time.After(eventWait(t)):
		t.Fatal("picture load did not end with its caller")
	}
}
