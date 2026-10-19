package service

import (
	"context"
	"errors"
	"testing"
	"time"

	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	res "github.com/openabstractions/abstraction-resource/go/client"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

// An explicit unload asks only the leases its match selects, in the
// asker's name with the person's cause, and stands until the holder answers, past any wait
// of the asker. The holder frees the bytes and says so; the end carries the
// bytes the card's total fell by and the lease is gone. Another program's
// lease with the same label is not asked and stays.
func TestUnloadAsksTheSelectedLeasesWithThePersonsReason(t *testing.T) {
	in := card(120 * gib)
	book := cardBook(t, in, BookOptions{Settle: 2 * time.Second})
	host := Subject{Program: `C:\oa\modelhostd.exe`, Account: "S-1-5-21-7-1001"}
	other := Subject{Program: `C:\other\app.exe`, Account: "S-1-5-21-7-1001"}
	held := book.Acquire(context.Background(), host, boundPeer(), instrument.Card0, 40*gib, 0)
	theirs := book.Acquire(context.Background(), other, boundPeer(), instrument.Card0, 20*gib, 0)
	if held.Outcome != wire.AcquireOutcomeAcquired || theirs.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatal(held.Outcome, theirs.Outcome)
	}
	book.Label(host, held.Lease.ID, "qwen")
	book.Label(other, theirs.Lease.ID, "qwen")
	in.mu.Lock()
	in.samples = []instrument.Sample{{PID: 100, Program: host.Program, Account: host.Account, Amount: 40 * gib},
		{PID: 200, Program: other.Program, Account: other.Account, Amount: 20 * gib}}
	in.at = time.Now()
	in.mu.Unlock()

	asked, _, done := book.AskUnload(t.Context(), asker(), true, func(program, label string) bool {
		return program == host.Program && label == "qwen"
	})
	if asked != 1 {
		t.Fatalf("asked %d leases, want the model host's one", asked)
	}
	page, err := book.Observe(context.Background(), host, "", 5000)
	if err != nil || len(page.Requests) != 1 {
		t.Fatalf("the model host observed %v, %v", page.Requests, err)
	}
	request := page.Requests[0]
	if want := res.UnloadReason(true, asker().Program); request.Lease != held.Lease.ID || request.Reason != want {
		t.Fatalf("request %+v, want lease %s with reason %s", request, held.Lease.ID, want)
	}
	// The holder frees the model's bytes, then answers.
	in.mu.Lock()
	in.samples[0].Amount = 0
	in.at = time.Now()
	in.mu.Unlock()
	book.Answer(host, request.ID, wire.YieldAnswerYielded, "")
	end := <-done
	if end.Freed != 40*gib || len(end.Answers) != 1 || end.Answers[0].Answer != AnswerYielded {
		t.Fatalf("end %+v", end)
	}
	kept := false
	for _, live := range book.Leases() {
		kept = kept || live.ID == theirs.Lease.ID
		if live.ID == held.Lease.ID {
			t.Fatal("the unloaded model's lease stayed")
		}
	}
	if !kept {
		t.Fatal("another program's lease with the same label went too")
	}
	if none, _, nothing := book.AskUnload(t.Context(), asker(), true, func(string, string) bool { return false }); none != 0 || len((<-nothing).Answers) != 0 {
		t.Fatal("an unload that selects no lease asked one")
	}
}

// The person's keep switch holds against an app's unload as it
// does against an Acquire: a holder the person keeps is never asked, and
// kept names it. The person's own unload, from an operator program,
// passes the switch and asks the holder in the operator's name.
func TestUnloadHonoursTheKeepSwitchForAnAppAndPassesItForThePerson(t *testing.T) {
	in := card(120 * gib)
	host := Subject{Program: `C:\oa\modelhostd.exe`, Account: "S-1-5-21-7-1001"}
	book := cardBook(t, in, BookOptions{Settle: 2 * time.Second, Yield: func(_ context.Context, program string) error {
		if program == host.Program {
			return errors.New("the person keeps this app's memory")
		}
		return nil
	}})
	held := book.Acquire(context.Background(), host, boundPeer(), instrument.Card0, 40*gib, 0)
	if held.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatal(held.Outcome)
	}
	book.Label(host, held.Lease.ID, "qwen")
	model := func(program, label string) bool { return program == host.Program && label == "qwen" }
	asked, kept, done := book.AskUnload(t.Context(), asker(), false, model)
	if asked != 0 || len(kept) != 1 || kept[0].Program != host.Program || kept[0].Amount != 40*gib || len((<-done).Answers) != 0 {
		t.Fatalf("an app's unload of a kept holder: asked %d, kept %v", asked, kept)
	}
	operator := Subject{Program: `C:\Program Files\OpenAbstractions\Abstraction Panel.exe`, Account: host.Account}
	asked, kept, _ = book.AskUnload(t.Context(), operator, true, model)
	if asked != 1 || len(kept) != 0 {
		t.Fatalf("the person's unload: asked %d, kept %v", asked, kept)
	}
	page, err := book.Observe(context.Background(), host, "", 5000)
	if err != nil || len(page.Requests) != 1 || page.Requests[0].Reason != res.UnloadReason(true, operator.Program) {
		t.Fatalf("the kept holder observed %+v, %v", page.Requests, err)
	}
}

// Ten unloads of one model while its first is open pose one request: each
// joins the open one and reads its answer.
func TestUnloadsOfOneModelJoinTheOpenRequest(t *testing.T) {
	in := card(120 * gib)
	book := cardBook(t, in, BookOptions{Settle: 2 * time.Second})
	host := Subject{Program: `C:\oa\modelhostd.exe`, Account: "S-1-5-21-7-1001"}
	held := book.Acquire(context.Background(), host, boundPeer(), instrument.Card0, 40*gib, 0)
	if held.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatal(held.Outcome)
	}
	book.Label(host, held.Lease.ID, "qwen")
	in.mu.Lock()
	in.samples = []instrument.Sample{{PID: 100, Program: host.Program, Account: host.Account, Amount: 40 * gib}}
	in.at = time.Now()
	in.mu.Unlock()
	model := func(program, label string) bool { return program == host.Program && label == "qwen" }
	var ends []<-chan Unloaded
	for range 10 {
		asked, _, done := book.AskUnload(t.Context(), asker(), false, model)
		if asked != 1 {
			t.Fatalf("asked %d", asked)
		}
		ends = append(ends, done)
	}
	page, err := book.Observe(context.Background(), host, "", 5000)
	if err != nil || len(page.Requests) != 1 {
		t.Fatalf("ten unloads posed %+v, %v", page.Requests, err)
	}
	in.mu.Lock()
	in.samples[0].Amount = 0
	in.at = time.Now()
	in.mu.Unlock()
	book.Answer(host, page.Requests[0].ID, wire.YieldAnswerYielded, "")
	for _, done := range ends {
		if end := <-done; len(end.Answers) != 1 || end.Answers[0].Answer != AnswerYielded {
			t.Fatalf("a joined unload read %+v", end)
		}
	}
}

// The person's unload raises an app's open unload of the same model: the
// holder is asked again with the person's cause, a later app's unload asks
// nothing more, and every caller reads the same end. The confirmed yield writes one Activity line naming the
// person.
func TestPersonUnloadRaisesOpenAppUnload(t *testing.T) {
	in := card(120 * gib)
	log := &recordedLog{}
	book := cardBook(t, in, BookOptions{Settle: 2 * time.Second, Log: log.logger()})
	host := Subject{Program: `C:\oa\modelhostd.exe`, Account: "S-1-5-21-7-1001"}
	agent := Subject{Program: `C:\agents\agent.exe`, Account: host.Account}
	panel := Subject{Program: `C:\Program Files\OpenAbstractions\Abstraction Panel.exe`, Account: host.Account}
	held := book.Acquire(context.Background(), host, boundPeer(), instrument.Card0, 40*gib, 0)
	if held.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatal(held.Outcome)
	}
	book.Label(host, held.Lease.ID, "qwen")
	in.mu.Lock()
	in.samples = []instrument.Sample{{PID: 100, Program: host.Program, Account: host.Account, Amount: 40 * gib}}
	in.at = time.Now()
	in.mu.Unlock()
	model := func(program, label string) bool { return program == host.Program && label == "qwen" }
	_, _, agentEnd := book.AskUnload(t.Context(), agent, false, model)
	page, err := book.Observe(context.Background(), host, "", 5000)
	if err != nil || len(page.Requests) != 1 || page.Requests[0].Reason != res.UnloadReason(false, agent.Program) {
		t.Fatalf("the agent's unload posed %+v, %v", page.Requests, err)
	}
	appRequest := page.Requests[0]
	_, _, personEnd := book.AskUnload(t.Context(), panel, true, model)
	_, _, laterEnd := book.AskUnload(t.Context(), agent, false, model)
	raised, err := book.Observe(context.Background(), host, page.Next, 5000)
	if err != nil || len(raised.Requests) != 1 {
		t.Fatalf("the person's join posed %+v, %v", raised.Requests, err)
	}
	if got := raised.Requests[0]; got.Lease != held.Lease.ID || got.Reason != res.UnloadReason(true, panel.Program) {
		t.Fatalf("the raise asked %+v", got)
	}
	in.mu.Lock()
	in.samples[0].Amount = 0
	in.at = time.Now()
	in.mu.Unlock()
	book.Answer(host, raised.Requests[0].ID, wire.YieldAnswerYielded, "")
	book.Answer(host, appRequest.ID, wire.YieldAnswerYielded, "")
	for _, done := range []<-chan Unloaded{agentEnd, personEnd, laterEnd} {
		if end := <-done; end.Freed != 40*gib || len(end.Answers) != 1 || end.Answers[0].Answer != AnswerYielded {
			t.Fatalf("a caller read %+v", end)
		}
	}
	if more, err := book.Observe(context.Background(), host, raised.Next, 0); err == nil && len(more.Requests) != 0 {
		t.Fatalf("a later app's unload asked again: %+v", more.Requests)
	}
	var lines []map[string]string
	for _, record := range log.records(t) {
		if record["oa_event"] == "resource.unloaded" {
			lines = append(lines, record)
		}
	}
	if len(lines) != 1 || lines[0]["asker.private"] != panel.Program || lines[0]["holder.private"] != host.Program ||
		lines[0]["cause"] != res.ReasonPersonUnload || lines[0]["amount.private"] != "42949672960" || lines[0]["msg"] != "Memory freed on request" {
		t.Fatalf("the Activity lines of the unload: %v", lines)
	}
}
