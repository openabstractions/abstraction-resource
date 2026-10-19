package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

// platformWake counts the platform wake requests the book holds.
type platformWake struct {
	mu       sync.Mutex
	taken    int
	released int
}

func (p *platformWake) keep(string) (func(), error) {
	p.mu.Lock()
	p.taken++
	p.mu.Unlock()
	return func() { p.mu.Lock(); p.released++; p.mu.Unlock() }, nil
}

func (p *platformWake) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.taken, p.released
}

// gpuLeases acquires a card lease and then a wake lease for who, as a GPU
// provider does before a video runs, and returns the wake lease's id.
func gpuLeases(t *testing.T, book *Book, who Subject) string {
	t.Helper()
	if card := book.Acquire(context.Background(), who, &identity.Peer{}, instrument.Card0, gib, 0); card.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatalf("card acquire read %s", card.Outcome)
	}
	wake := book.Acquire(context.Background(), who, &identity.Peer{}, ResourceAwake, 0, 0)
	if wake.Outcome != wire.AcquireOutcomeAcquired || wake.Lease == nil {
		t.Fatalf("wake acquire read %s", wake.Outcome)
	}
	return wake.Lease.ID
}

// RES-A1: a platform that refuses the wake request is recorded once per
// refusal, not once per save while the lease is renewed.
func TestARefusedPlatformWakeRequestIsRecordedOnce(t *testing.T) {
	now := time.Now()
	log := &recordedLog{}
	book := cardBook(t, card(120*gib), BookOptions{Log: log.logger(), Now: func() time.Time { return now },
		KeepSystemAwake: func(string) (func(), error) { return nil, errors.New("no power request") }})
	gpu := Subject{Program: `C:\oa\modelhostd.exe`, Account: "S-1-5-21-7-1001"}
	id := gpuLeases(t, book, gpu)
	for range 5 {
		book.Renew(gpu, id)
	}
	refused := 0
	for _, record := range log.records(t) {
		if record["oa_event"] == "resource.refused" && record["resource"] == ResourceAwake {
			refused++
		}
	}
	if refused != 1 {
		t.Fatalf("%d refused records for one refusal", refused)
	}
}

// RES-A1: acquired wake leases of GPU holders keep one system wake request
// while any lives; the last release or expiry gives it back, and a
// connection-owned hold takes none.
func TestAcquiredWakeLeasesHoldOnePlatformRequest(t *testing.T) {
	now := time.Now()
	wake := &platformWake{}
	book := cardBook(t, card(120*gib), BookOptions{Now: func() time.Time { return now }, KeepSystemAwake: wake.keep})
	gpu := Subject{Program: `C:\oa\modelhostd.exe`, Account: "S-1-5-21-7-1001"}
	other := Subject{Program: `C:\oa\thenoise.exe`, Account: "S-1-5-21-7-1001"}
	first := gpuLeases(t, book, gpu)
	gpuLeases(t, book, other)
	if taken, released := wake.counts(); taken != 1 || released != 0 {
		t.Fatalf("two wake leases took %d platform requests and released %d", taken, released)
	}
	if !book.Release(gpu, first).Applied {
		t.Fatal("release")
	}
	if _, released := wake.counts(); released != 0 {
		t.Fatal("the platform request ended while a wake lease still lived")
	}
	now = now.Add(2 * DefaultLifetime)
	book.Expire()
	if taken, released := wake.counts(); taken != 1 || released != 1 {
		t.Fatalf("after the last lease expired: taken %d released %d", taken, released)
	}
	held, release := book.HoldAwake(gpu, "a connection-owned hold keeps its own request in rights")
	if held == "" {
		t.Fatal("no connection-owned hold")
	}
	release()
	if taken, _ := wake.counts(); taken != 1 {
		t.Fatalf("a connection-owned hold took a second platform request: %d", taken)
	}
}
