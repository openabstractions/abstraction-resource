package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

func askerNamed(name string) Subject {
	return Subject{Program: fixtureProgram(`C:\askers\` + name + `.exe`), Account: "S-1-5-21-7-" + name}
}

// Two askers reach the same lease holder at the same moment and both of
// their yield requests are parked until the test releases them together,
// proving two waiters on one yield rather than assuming a scheduling
// accident. The
// pool fits only one of the two 60 GiB requests once the holder's 70 GiB
// comes back, so both see enough free the instant the yield settles.
// Book.grant decides against the bytes free under its own lock at that
// moment: the ask that runs first finds them, and the other's check, run
// after the winner's lease is already written, reads not enough. The loser
// re-enters the ask sequence, finds only the winner's own fresh lease left to
// ask, gets no answer from it before its deadline, and reads
// holders_refused.
func TestGrantIsDecidedUnderTheLockAgainstAConcurrentGrant(t *testing.T) {
	in := card(100 * gib)
	book := cardBook(t, in, BookOptions{Settle: 200 * time.Millisecond})
	paused := newHolder(t, book, in, "paused", 70*gib, func(h *holder) { h.pause = make(chan struct{}) })
	x, y := askerNamed("x"), askerNamed("y")
	const waitMs = 300

	var results [2]wire.AcquireResult
	var run sync.WaitGroup
	run.Add(2)
	go func() {
		defer run.Done()
		results[0] = book.Acquire(context.Background(), x, boundPeer(), instrument.Card0, 60*gib, waitMs)
	}()
	go func() {
		defer run.Done()
		results[1] = book.Acquire(context.Background(), y, boundPeer(), instrument.Card0, 60*gib, waitMs)
	}()

	// Both askers' requests provably reach the one holder before it is let
	// to yield.
	paused.request(t)
	paused.request(t)
	close(paused.pause)
	run.Wait()

	acquired, refused := 0, 0
	var winner *wire.AcquireResult
	for i := range results {
		switch results[i].Outcome {
		case wire.AcquireOutcomeAcquired:
			acquired++
			winner = &results[i]
		case wire.AcquireOutcomeHoldersRefused:
			refused++
		default:
			t.Fatalf("outcome %s, want acquired or holders_refused: %+v", results[i].Outcome, results[i])
		}
	}
	if acquired != 1 || refused != 1 {
		t.Fatalf("outcomes %+v; want exactly one acquired and one holders_refused, never both and never neither", results)
	}
	if winner.Lease == nil {
		t.Fatalf("the winner's own result carries no lease: %+v", winner)
	}
	live := book.Leases()
	if len(live) != 1 || live[0].ID != winner.Lease.ID || live[0].Amount != 60*gib {
		t.Fatalf("the book holds %+v after the race, want exactly the winner's own %d-byte grant", live, 60*gib)
	}
}

func TestLeaseAdmissionRepeatsOriginalDecisionAndReading(t *testing.T) {
	for _, path := range []string{"Acquire", "AcquireFor", "AcquireFree"} {
		for _, next := range []struct {
			name  string
			err   error
			want  string
			reads int
		}{
			{"allow", nil, "acquired", 2},
			{"block", errors.New("fixture hold blocked"), "not_permitted", 1},
			{"unavailable", ErrPolicyUnavailable, "unavailable", 1},
		} {
			t.Run(path+"/"+next.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx := t.Context()
					peer, who := boundPeer(), asker()
					controller := askerNamed("controller")
					resource := instrument.Card0
					if path == "AcquireFor" {
						resource = ResourceAwake
					}
					in := &grantGateInstrument{in: card(100 * gib), entered: make(chan struct{}), proceed: make(chan struct{})}
					decisions := 0
					decide := func(gotCtx context.Context, action, key string) error {
						if gotCtx != ctx || action != ActionHold || key != resource {
							t.Error("acquire changed its original context, action or resource")
						}
						decisions++
						if decisions == 1 {
							return nil
						}
						return next.err
					}
					book, err := OpenBook(BookOptions{Table: NewTable(in, nil, DefaultAge),
						KeepSystemAwake: func(string) (func(), error) { return func() {}, nil },
						Hold: func(c context.Context, p *identity.Peer, action, key string) error {
							if path == "AcquireFor" || p != peer {
								t.Error("policy did not see the original bound peer")
							}
							return decide(c, action, key)
						},
						Standing: func(c context.Context, subject Subject, action, key string) error {
							if path != "AcquireFor" || subject != who {
								t.Error("Standing did not see the original delegated owner")
							}
							return decide(c, action, key)
						},
					})
					if err != nil {
						t.Fatal(err)
					}
					type disposition struct {
						outcome string
						lease   *wire.Lease
						asked   int
					}
					done := make(chan disposition, 1)
					go func() {
						switch path {
						case "Acquire":
							got := book.Acquire(ctx, who, peer, resource, gib, 0)
							done <- disposition{got.Outcome.String(), got.Lease, len(got.Asked)}
						case "AcquireFor":
							got := book.acquireFor(ctx, who, controller, identity.Process{PID: 700}, resource, gib, 0)
							done <- disposition{got.Outcome.String(), got.Lease, len(got.Asked)}
						case "AcquireFree":
							got := book.AcquireFree(ctx, who, peer, resource, gib)
							done <- disposition{got.Outcome.String(), got.Lease, len(got.Asked)}
						}
					}()
					<-in.entered
					if err := book.RecheckChecked(ctx); err != nil {
						t.Error(err)
					}
					if live := book.Leases(); len(live) != 0 {
						t.Errorf("lease published during the first reading: %+v", live)
					}
					close(in.proceed)
					got := <-done
					if got.outcome != next.want || (got.lease != nil) != (next.err == nil) || got.asked != 0 ||
						decisions != 2 || in.in.reads != next.reads {
						t.Fatalf("outcome=%s, lease=%v, asks=%d, decisions=%d, reads=%d; want %s and %d reads",
							got.outcome, got.lease, got.asked, decisions, in.in.reads, next.want, next.reads)
					}
					if got.lease != nil {
						book.mu.Lock()
						live := book.leases[got.lease.ID]
						book.mu.Unlock()
						if live == nil || live.subject() != who {
							t.Fatalf("lease had unexpected owner: %+v; want %v", live, who)
						}
						book.Release(who, got.lease.ID)
					}
				})
			})
		}
	}
}

func TestLeaseAdmissionRefreshesBeforeYielding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := boundPeer()
		ctx := t.Context()
		resource := instrument.Card0
		holder := askerNamed("holder")
		asker := askerNamed("waiting")
		block := false
		book := cardBook(t, card(100*gib), BookOptions{Hold: func(_ context.Context, got *identity.Peer, _, _ string) error {
			if got == peer && block {
				return errors.New("fixture hold blocked")
			}
			return nil
		}})
		held := book.Acquire(ctx, holder, boundPeer(), resource, 90*gib, 0)
		if held.Outcome != wire.AcquireOutcomeAcquired {
			t.Fatal(held)
		}
		waiting, proceed := make(chan struct{}), make(chan struct{})
		book.afterFirstTry = func() {
			close(waiting)
			<-proceed
		}
		done := make(chan wire.AcquireResult, 1)
		go func() { done <- book.Acquire(ctx, asker, peer, resource, 20*gib, MaxAcquireWait.Milliseconds()) }()
		<-waiting
		block = true
		if err := book.RecheckChecked(ctx); err != nil {
			t.Error(err)
		}
		book.mu.Lock()
		queued := book.asking[book.table.poolOf(resource)]
		book.mu.Unlock()
		if queued != 1 {
			t.Errorf("waiting acquisitions=%d; want one in its original place", queued)
		}
		close(proceed)
		got := <-done
		if got.Outcome != wire.AcquireOutcomeNotPermitted || got.Lease != nil || len(got.Asked) != 0 {
			t.Fatalf("stale authorization produced an ask: %+v", got)
		}
		live := book.Leases()
		if len(live) != 1 || live[0].ID != held.Lease.ID {
			t.Fatalf("waiting caller changed the holder's lease: %+v", live)
		}
	})
}

func TestLeaseAdmissionKeepsTheAnswerFromAnIssuedYield(t *testing.T) {
	in := card(100 * gib)
	peer := boundPeer()
	var blocked atomic.Bool
	book := cardBook(t, in, BookOptions{Hold: func(_ context.Context, got *identity.Peer, _, _ string) error {
		if got == peer && blocked.Load() {
			return errors.New("fixture hold blocked")
		}
		return nil
	}})
	held := newHolder(t, book, in, "yielding", 90*gib, func(h *holder) { h.manual = true })
	done := make(chan wire.AcquireResult, 1)
	go func() {
		done <- book.Acquire(t.Context(), asker(), peer, instrument.Card0, 20*gib, MaxAcquireWait.Milliseconds())
	}()
	request := held.request(t)
	blocked.Store(true)
	if err := book.RecheckChecked(t.Context()); err != nil {
		t.Fatal(err)
	}
	held.free()
	book.Answer(held.who, request.ID, wire.YieldAnswerYielded, "")
	got := <-done
	if got.Outcome != wire.AcquireOutcomeNotPermitted || got.Lease != nil ||
		len(got.Asked) != 1 || got.Asked[0].Answer != AnswerYielded || got.Asked[0].Amount != 90*gib {
		t.Fatalf("decision after the issued yield: %+v", got)
	}
}

type yieldPlanFixtureInstrument struct {
	*fake
	readsUntilPose int
	selected       chan struct{}
	proceed        chan struct{}
}

func (in *yieldPlanFixtureInstrument) Read(resource string) (instrument.Reading, error) {
	in.readsUntilPose--
	if in.readsUntilPose == 0 {
		close(in.selected)
		<-in.proceed
	}
	return in.fake.Read(resource)
}

func TestAcquireReplansBeforeIssuingADisplacedYield(t *testing.T) {
	for _, test := range []struct {
		name        string
		usesGroup   bool
		stableCover bool
	}{
		{name: "foreign occupancy makes the eviction infeasible"},
		{name: "former borrower does not appear in the new cover", usesGroup: true},
		{name: "changed balance still admits the same smallest cover", stableCover: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				in := &yieldPlanFixtureInstrument{fake: card(100 * gib), selected: make(chan struct{}), proceed: make(chan struct{})}
				book, err := OpenBook(BookOptions{Table: NewTable(in, nil, DefaultAge), Hold: permitGate, Yield: permitYield})
				if err != nil {
					t.Fatal(err)
				}
				resource := instrument.Card0
				holder, borrower := askerNamed("holder"), askerNamed("borrower")
				borrower.Account = holder.Account
				held := book.Acquire(ctx, holder, boundPeer(), resource, 60*gib, 0)
				if held.Lease == nil {
					t.Fatalf("holder: %+v", held)
				}
				var borrowLease string
				amount := 50 * gib
				if test.usesGroup {
					amount = 80 * gib
					borrowed := book.Acquire(ctx, borrower, boundPeer(), resource, 10*gib, 0)
					if borrowed.Lease == nil {
						t.Fatalf("borrower: %+v", borrowed)
					}
					borrowLease = borrowed.Lease.ID
					if got := book.AddBorrower(ctx, holder, boundPeer(), held.Lease.ID, borrowLease, borrower.Program); got.Outcome != wire.GroupChangeOutcomeApplied {
						t.Fatalf("add borrower: %+v", got)
					}
				} else {
					in.samples = []instrument.Sample{{Program: "separate fixture workload", Account: "other", Amount: 40 * gib}}
				}

				// The first grant check and three planning reads complete.
				// Hold the next read, immediately before question publication.
				in.readsUntilPose = 5
				done := make(chan wire.AcquireResult, 1)
				go func() {
					done <- book.Acquire(ctx, asker(), boundPeer(), resource, amount, MaxAcquireWait.Milliseconds())
				}()
				<-in.selected
				in.mu.Lock()
				readsBeforePose := in.reads
				in.mu.Unlock()
				if test.usesGroup {
					if got := book.RemoveBorrower(ctx, holder, boundPeer(), held.Lease.ID, borrowLease); got.Outcome != wire.GroupChangeOutcomeApplied {
						t.Errorf("remove borrower: %+v", got)
					}
				} else {
					in.mu.Lock()
					if test.stableCover {
						in.samples[0].Amount = 45 * gib
					} else {
						in.samples[0].Amount = 70 * gib
					}
					in.mu.Unlock()
				}
				close(in.proceed)
				synctest.Wait()

				book.mu.Lock()
				var questions []*question
				for _, pending := range book.waiting {
					questions = append(questions, pending)
				}
				book.mu.Unlock()
				wantAsked := 0
				wantOutcome := wire.AcquireOutcomeInsufficient
				if test.usesGroup || test.stableCover {
					wantAsked = 1
					wantOutcome = wire.AcquireOutcomeHoldersRefused
					if len(questions) != 1 || questions[0].lease != held.Lease.ID {
						t.Fatalf("replacement plan issued %d questions; want the holder alone", len(questions))
					}
					if test.stableCover {
						in.mu.Lock()
						reads := in.reads - readsBeforePose
						in.mu.Unlock()
						if reads != 1 {
							t.Fatalf("valid cover took %d reads after planning; want one final read", reads)
						}
					}
					book.Answer(holder, questions[0].request.ID, wire.YieldAnswerRefused, "")
				} else if len(questions) != 0 {
					t.Fatalf("infeasible replacement plan issued %d questions", len(questions))
				}
				got := <-done
				if got.Outcome != wantOutcome || got.Lease != nil ||
					len(got.Asked) != wantAsked || wantAsked == 1 && got.Asked[0].Holder != holder.Program {
					t.Fatalf("acquire after displacement: %+v", got)
				}
			})
		})
	}
}

func TestSmallestCoverRecordsItsValidShortfalls(t *testing.T) {
	first, second, third := &record{Amount: 4}, &record{Amount: 6}, &record{Amount: 9}
	set, bounds := smallestCover([]*record{first, second, third}, 7)
	if len(set) != 1 || set[0] != third || bounds != (coverRange{above: 6, through: 9}) {
		t.Fatalf("exact cover: %v, bounds: %+v", set, bounds)
	}
	long := []*record{first, second, third}
	for len(long) <= 16 {
		long = append(long, &record{Amount: 5})
	}
	set, bounds = smallestCover(long, 7)
	if len(set) != 2 || set[0] != first || set[1] != second || bounds != (coverRange{above: 4, through: 10}) {
		t.Fatalf("ordered cover: %v, bounds: %+v", set, bounds)
	}
}
