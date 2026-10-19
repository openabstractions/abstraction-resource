package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	resourceclient "github.com/openabstractions/abstraction-resource/go/client"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

const pendingFixtureKey = "test-card-acquire-1"
const pendingFixtureEndpoint = "OA_TEST_RESOURCE_PENDING_FIXTURE_ENDPOINT"

func TestFramedPendingAcquireScopesEachRequest(t *testing.T) {
	const cardRequest = pendingFixtureKey
	const gatedRequest = "test-policy-acquire-2"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	entered := make(chan Subject, 1)
	releaseOther := make(chan struct{})
	ownProgram := self(t)
	var gateLaterRequests atomic.Bool
	var gatedDecisions atomic.Int32
	in := card(120 * gib)
	book := cardBook(t, in, BookOptions{Hold: func(call context.Context, peer *identity.Peer, _, resource string) error {
		if !gateLaterRequests.Load() {
			return nil
		}
		if resource != instrument.Card0 {
			return fmt.Errorf("test Hold called for %q rather than %q", resource, instrument.Card0)
		}
		who, err := SubjectFromPeer(peer)
		if err != nil {
			return err
		}
		gatedDecisions.Add(1)
		select {
		case entered <- who:
		case <-call.Done():
			return ErrPolicyUnavailable
		}
		if identity.SameSubjectProgram(who.Program, ownProgram) {
			<-call.Done()
		} else {
			select {
			case <-releaseOther:
			case <-call.Done():
			}
		}
		return ErrPolicyUnavailable
	}})
	holder := newHolder(t, book, in, "held-card", 100*gib, manual)
	client, endpoint := serveEndpointFixture(t, book.table, permitGate, book)
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	secondCtx, cancelSecond := context.WithCancel(ctx)
	defer cancelSecond()
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := client.AcquireRequestContext(firstCtx, cardRequest, instrument.Card0, 60*gib, 30*time.Second)
		firstDone <- err
	}()
	holder.request(t)
	gateLaterRequests.Store(true)
	go func() {
		_, err := client.AcquireRequestContext(secondCtx, gatedRequest, instrument.Card0, 60*gib, 30*time.Second)
		secondDone <- err
	}()
	var ownSubject Subject
	select {
	case ownSubject = <-entered:
		if !identity.SameSubjectProgram(ownSubject.Program, ownProgram) {
			t.Fatalf("the second acquire was not bound to the first program: %+v", ownSubject)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	first, err := client.ObservePending(ctx, cardRequest, 0, 30*time.Second)
	if err != nil || first.Outcome != wire.PendingOutcomeWaiting || first.Word != WaitingAnotherApp || first.Revision <= 1 {
		t.Fatalf("card wait: %+v, %v", first, err)
	}
	second, err := client.ObservePending(ctx, gatedRequest, 0, 30*time.Second)
	if err != nil || second != (wire.PendingAcquire{Outcome: wire.PendingOutcomeWaiting, Revision: 1}) {
		t.Fatalf("unrelated request's own initial wait: %+v, %v", second, err)
	}
	duplicate, err := client.AcquireRequestContext(ctx, gatedRequest, instrument.Card0, 60*gib, 0)
	if err != nil || duplicate.Outcome != wire.AcquireOutcomeInvalid || duplicate.Asked == nil || len(duplicate.Asked) != 0 || gatedDecisions.Load() != 1 {
		t.Fatalf("duplicate reached the rights gate or returned the wrong outcome: %+v, %v", duplicate, err)
	}
	checkOtherPendingProgram(t, ctx, client, endpoint, ownSubject, first, entered, releaseOther)
	unchanged, err := client.ObservePending(ctx, gatedRequest, second.Revision, time.Millisecond)
	if err != nil || unchanged != second {
		t.Fatalf("wait expiry changed the result: %+v, %v", unchanged, err)
	}
	observed := make(chan wire.PendingAcquire, 1)
	observeErr := make(chan error, 1)
	go func() {
		result, err := client.ObservePending(ctx, cardRequest, first.Revision, 30*time.Second)
		observed <- result
		observeErr <- err
	}()
	waitForPendingObserver(t, ctx, book)
	cancelFirst()
	select {
	case ended := <-observed:
		if err := <-observeErr; err != nil || ended.Outcome != wire.PendingOutcomeNone || ended.Word != "" || ended.Revision <= first.Revision {
			t.Fatalf("the parked observer missed the terminal occurrence: %+v, %v", ended, err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if live, err := client.ObservePending(ctx, gatedRequest, 0, 0); err != nil || live != second {
		t.Fatalf("cancelling one acquire touched the other: %+v, %v", live, err)
	}
	cancelSecond()
	for _, done := range []chan error{firstDone, secondDone} {
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("cancelled acquire returned a result")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func checkOtherPendingProgram(t *testing.T, ctx context.Context, client *resourceclient.Client, endpoint string, original Subject, held wire.PendingAcquire, entered <-chan Subject, release chan<- struct{}) {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	programBytes, err := os.ReadFile(program)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other-lease-app")
	if runtime.GOOS == "windows" {
		other += ".exe"
	}
	if err := os.WriteFile(other, programBytes, 0o700); err != nil {
		t.Fatal(err)
	}
	childCtx, stop := context.WithCancel(ctx)
	defer stop()
	command := exec.CommandContext(childCtx, other, "-test.run=^TestPendingOtherProgramFixture$")
	command.Env = append(os.Environ(), pendingFixtureEndpoint+"="+endpoint)
	done := make(chan struct{})
	var output []byte
	var childErr error
	go func() {
		defer close(done)
		output, childErr = command.CombinedOutput()
	}()
	t.Cleanup(func() {
		stop()
		var deadline <-chan time.Time
		if end, ok := t.Deadline(); ok {
			timer := time.NewTimer(time.Until(end))
			defer timer.Stop()
			deadline = timer.C
		}
		select {
		case <-done:
		case <-deadline:
			t.Error("the owned pending-request test process did not stop")
		}
	})
	select {
	case who := <-entered:
		if who.Account != original.Account || !identity.SameSubjectProgram(who.Program, other) || who.same(original) {
			t.Fatalf("the same-key acquire was not bound to the independent program: %+v", who)
		}
	case <-done:
		t.Fatalf("the other program ended before reaching its own Hold: %v\n%s", childErr, output)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if reading, err := client.ObservePending(ctx, pendingFixtureKey, 0, 0); err != nil || reading != held {
		t.Fatalf("the independent program's same key changed the original occurrence: %+v, %v", reading, err)
	}
	close(release)
	select {
	case <-done:
		if childErr != nil {
			t.Fatalf("the other program's native fixture failed: %v\n%s", childErr, output)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestPendingOtherProgramFixture(t *testing.T) {
	endpoint := os.Getenv(pendingFixtureEndpoint)
	if endpoint == "" {
		return
	}
	stem := fmt.Sprintf("resource-table-test-%d-", os.Getppid())
	suffix := strings.TrimPrefix(filepath.Base(endpoint), "openabstractions-"+stem)
	number, _, _ := strings.Cut(strings.TrimSuffix(suffix, ".sock"), "-")
	id, err := strconv.Atoi(number)
	if err != nil || id < 0 || id >= 1_000_000 || endpoint != listen.Endpoint(stem+strconv.Itoa(id)) {
		t.Fatal("foreign-program fixture endpoint does not belong to its parent test")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	client := resourceclient.NewWithTransport(listen.FrameClient{Endpoint: endpoint})
	read, err := client.ObservePending(ctx, pendingFixtureKey, 0, 0)
	if err != nil || read != (wire.PendingAcquire{Outcome: wire.PendingOutcomeNone}) {
		t.Fatalf("the independent program could read the other app's pending key: %+v, %v", read, err)
	}
	acquire, err := client.AcquireRequestContext(ctx, pendingFixtureKey, instrument.Card0, 60*gib, 15*time.Second)
	if err != nil || acquire.Outcome != wire.AcquireOutcomeUnavailable || len(acquire.Asked) != 0 {
		t.Fatalf("the independent program's same key did not reach its own unavailable Hold: %+v, %v", acquire, err)
	}
}

func waitForPendingObserver(t *testing.T, ctx context.Context, book *Book) {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for book.pendingObserve.Waiting() == 0 {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
		}
	}
}

func TestPendingObserverRetainsTheEndedOccurrenceWhenKeyIsReused(t *testing.T) {
	const request = "reused-request-key"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{}, 2)
	book := cardBook(t, card(120*gib), BookOptions{Hold: func(call context.Context, _ *identity.Peer, _, _ string) error {
		entered <- struct{}{}
		<-call.Done()
		return ErrPolicyUnavailable
	}})
	who := asker()
	start := func() (context.CancelFunc, chan wire.AcquireResult) {
		acquire, stop := context.WithCancel(ctx)
		done := make(chan wire.AcquireResult, 1)
		go func() { done <- book.acquireRequest(acquire, who, boundPeer(), request, instrument.Card0, 1, 30000) }()
		select {
		case <-entered:
		case <-ctx.Done():
			stop()
			t.Fatal(ctx.Err())
		}
		return stop, done
	}
	stopFirst, firstDone := start()
	defer stopFirst()
	reading, allow := make(chan struct{}), make(chan struct{})
	observed := make(chan wire.PendingAcquire, 1)
	go func() {
		var first atomic.Bool
		observed <- book.observePending(ctx, who, request, 1, 30000, func() error {
			if first.CompareAndSwap(false, true) {
				close(reading)
				select {
				case <-allow:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})
	}()
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stopFirst()
	receiveAcquire(t, firstDone)
	stopSecond, secondDone := start()
	defer stopSecond()
	close(allow)
	select {
	case result := <-observed:
		if result != (wire.PendingAcquire{Outcome: wire.PendingOutcomeNone, Revision: 2}) {
			t.Fatalf("the old observer followed the replacement occurrence: %+v", result)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if current := book.observePending(ctx, who, request, 0, 0, func() error { return nil }); current != (wire.PendingAcquire{Outcome: wire.PendingOutcomeWaiting, Revision: 1}) {
		t.Fatalf("the replacement did not start at revision 1: %+v", current)
	}
	stopSecond()
	receiveAcquire(t, secondDone)
}

// A fixture holder delays its yield: the waiting client reads the card word
// from its own pending acquire, and the word clears with the grant (P-J3a).
func TestAcquireWatchedReadsTheHolderWordAndClearsOnGrant(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	in := card(120 * gib)
	book := cardBook(t, in, BookOptions{})
	held := newHolder(t, book, in, "held-card", 100*gib, manual)
	client, _ := serveEndpointFixture(t, book.table, permitGate, book)
	words := make(chan string, 8)
	type outcome struct {
		result wire.AcquireResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := client.AcquireWatched(ctx, instrument.Card0, 60*gib, 20*time.Second, func(word string) { words <- word })
		done <- outcome{result, err}
	}()
	request := held.request(t)
	select {
	case word := <-words:
		if word != WaitingAnotherApp {
			t.Fatalf("the waiting client read %q, want %q", word, WaitingAnotherApp)
		}
	case <-ctx.Done():
		t.Fatal("the waiting client never read the holder word: ", ctx.Err())
	}
	held.free()
	book.Answer(held.who, request.ID, wire.YieldAnswerYielded, "")
	var got outcome
	select {
	case got = <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got.err != nil || got.result.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatalf("the acquire was not granted after the yield: %+v, %v", got.result, got.err)
	}
	select {
	case word := <-words:
		if word != "" {
			t.Fatalf("the word after the grant is %q, want it cleared", word)
		}
	default:
		t.Fatal("the word was not cleared on the grant")
	}
}
