package service

import (
	"context"
	"time"

	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	res "github.com/openabstractions/abstraction-resource/go/client"
)

// Unloaded is the end of an explicit unload: the bytes the resources'
// totals fell by and each answer, borrowers' before their holding's.
type Unloaded struct {
	Freed   int64
	Answers []wire.YieldRecord
}

// openUnload is one holding's explicit unload while it runs. A later
// unload of the holding waits on done and reads the same end. The person's
// unload that joins an app's raises it: person names the person and raised
// closes, and from then on each holder is asked with the person's cause.
// b.mu guards person.
type openUnload struct {
	done   chan struct{}
	end    Unloaded
	person *Subject
	raised chan struct{}
}

// AskUnload asks every live lease match selects to yield, as an Acquire
// asks a holder, in who's name. person is the person's unload:
// it passes the person's keep switch and its holder holds back new calls
// until the stop. Any other caller's skips a holding whose holder or
// borrower the person keeps, and kept names those programs. A lent
// holding's borrowers are asked first; the holding is asked once each of
// them yielded. A holding with an unload already open joins it and reads
// its end. The stronger cause wins: the person's unload raises an app's
// open one, whose holders are asked again with the person's cause, and an
// app's never weakens the person's. asked counts the holdings asked; done
// receives the end once every request is answered. The requests stand
// until answered or the serving Host stops, whatever the asker's own wait,
// and the Host joins them at stop.
// ctx bounds the keep-switch reads when no Host serves the Book.
func (b *Book) AskUnload(ctx context.Context, who Subject, person bool, match func(program, label string) bool) (asked int, kept []string, done <-chan Unloaded) {
	out := make(chan Unloaded, 1)
	batch := b.beginBorrowerBatch()
	if batch == nil {
		out <- Unloaded{}
		return 0, nil, out
	}
	b.mu.Lock()
	now := b.now()
	host := b.wakeHost
	type holding struct {
		live      *record
		borrowers []*record
	}
	var holdings []holding
	for _, live := range b.leases {
		if live.held || !live.RenewBy.After(now) || !match(live.Program, live.Label) {
			continue
		}
		var borrowers []*record
		for _, member := range b.liveBorrowersLocked(live) {
			if member.RenewBy.After(now) {
				borrowers = append(borrowers, member)
			}
		}
		holdings = append(holdings, holding{live, borrowers})
	}
	b.mu.Unlock()
	stand := ctx
	if host != nil {
		stand = host.ctx
	}
	// The keep switch is decided outside the Book, for each holder and
	// borrower a holding would ask.
	if !person {
		asking := holdings[:0]
		for _, h := range holdings {
			keeps := ""
			for _, member := range append([]*record{h.live}, h.borrowers...) {
				if member.Program != who.Program && b.kept(stand, member.Program) {
					keeps = member.Program
					break
				}
			}
			if keeps != "" {
				kept = append(kept, keeps)
				continue
			}
			asking = append(asking, h)
		}
		holdings = asking
	}
	// Each holding either joins its open unload or opens one, decided now,
	// so an unload asked while another is open always joins it.
	b.mu.Lock()
	batch.remaining += len(holdings)
	if b.unloads == nil {
		b.unloads = map[string]*openUnload{}
	}
	opens := make([]*openUnload, len(holdings))
	joined := make([]bool, len(holdings))
	for i, h := range holdings {
		if open := b.unloads[h.live.ID]; open != nil {
			opens[i], joined[i] = open, true
			if person && open.person == nil {
				open.person = &who
				close(open.raised)
			}
			continue
		}
		opens[i] = &openUnload{done: make(chan struct{}), raised: make(chan struct{})}
		if person {
			opens[i].person = &who
			close(opens[i].raised)
		}
		b.unloads[h.live.ID] = opens[i]
	}
	b.mu.Unlock()
	batch.done(1)
	if len(holdings) == 0 {
		out <- Unloaded{}
		return 0, kept, out
	}
	// ask asks one member with the open unload's cause now. Asked with an
	// app's cause, a raise while it waits asks again with the person's, and
	// the member's answer is the yielded one if either yielded.
	ask := func(open *openUnload, member *record) wire.YieldRecord {
		b.mu.Lock()
		raiser := open.person
		label := member.Label
		b.mu.Unlock()
		// A confirmed yield is the act's Activity line.
		line := func(record wire.YieldRecord, by Subject, cause string) wire.YieldRecord {
			if record.Answer == AnswerYielded {
				b.record(auditRecord{Event: "unloaded", Asker: by.Program, Holder: member.Program, Lease: member.ID, Label: label,
					Resource: member.Resource, Amount: record.Amount, Cause: cause, TookMS: record.TookMs})
			}
			return record
		}
		if raiser != nil {
			return line(b.awaitAnswer(stand, b.poseFor(*raiser, member, member.Resource, nil, host, res.UnloadReason(true, raiser.Program)), time.Time{}, nil),
				*raiser, res.ReasonPersonUnload)
		}
		answers := make(chan wire.YieldRecord, 2)
		first := b.poseFor(who, member, member.Resource, nil, host, res.UnloadReason(false, who.Program))
		go func() { answers <- b.awaitAnswer(stand, first, time.Time{}, nil) }()
		select {
		case record := <-answers:
			return line(record, who, res.ReasonAppUnload)
		case <-open.raised:
		}
		b.mu.Lock()
		raiser = open.person
		b.mu.Unlock()
		second := b.poseFor(*raiser, member, member.Resource, nil, host, res.UnloadReason(true, raiser.Program))
		go func() { answers <- b.awaitAnswer(stand, second, time.Time{}, nil) }()
		record := <-answers
		if other := <-answers; record.Answer != AnswerYielded {
			record = other
		}
		return line(record, *raiser, res.ReasonPersonUnload)
	}
	ends := make(chan Unloaded, len(holdings))
	for i, h := range holdings {
		open := opens[i]
		if joined[i] {
			go func() {
				defer batch.done(1)
				select {
				case <-open.done:
					ends <- open.end
				case <-stand.Done():
					ends <- Unloaded{}
				}
			}()
			continue
		}
		go func() {
			defer batch.done(1)
			var end Unloaded
			add := func(record wire.YieldRecord) bool {
				end.Answers = append(end.Answers, record)
				if record.Answer != AnswerYielded {
					return false
				}
				end.Freed += record.Amount
				return true
			}
			lent := true
			for _, borrower := range h.borrowers {
				lent = add(ask(open, borrower)) && lent
			}
			if lent {
				add(ask(open, h.live))
			}
			open.end = end
			b.mu.Lock()
			delete(b.unloads, h.live.ID)
			b.mu.Unlock()
			close(open.done)
			ends <- end
		}()
	}
	go func() {
		var all Unloaded
		for range holdings {
			end := <-ends
			all.Freed += end.Freed
			all.Answers = append(all.Answers, end.Answers...)
		}
		out <- all
	}()
	return len(holdings), kept, out
}
