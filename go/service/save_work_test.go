package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cas "github.com/openabstractions/abstraction-cas/go"
	identity "github.com/openabstractions/abstraction-identity"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	"github.com/openabstractions/abstraction-resource/go/instrument"
)

func TestLeaseSavesCoalesceWithoutBlockingCheckedRefusal(t *testing.T) {
	active := make(chan struct{})
	attempts := make(chan []byte, 4)
	resume := make(chan struct{})
	var activeOnce sync.Once
	var refused atomic.Bool
	log := &recordedLog{}
	path := filepath.Join(t.TempDir(), "leases.json")
	book := cardBook(t, card(120*gib), BookOptions{Path: path, Log: log.logger(),
		Standing: func(_ context.Context, _ Subject, _, _ string) error {
			activeOnce.Do(func() { close(active) })
			if refused.Load() {
				return errors.New("fixture lease was refused")
			}
			return nil
		},
	})
	lease := book.Acquire(t.Context(), restoredWakeOwner, &identity.Peer{}, instrument.Card0, gib, 0)
	if lease.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatal(lease)
	}
	book.mu.Lock()
	book.joinSavesLocked()
	book.saves.write = func(path string, data []byte) {
		select {
		case attempts <- data:
		case <-t.Context().Done():
			return
		}
		select {
		case <-resume:
			writeLeaseFile(path, data)
		case <-t.Context().Done():
		}
	}
	book.mu.Unlock()
	host := newRestoredWakeHost(t, book)
	stopping := make(chan struct{})
	host.OnStopped = func() { close(stopping) }
	served := make(chan error, 1)
	go func() { served <- host.Serve(t.Context()) }()
	receiveRestoredWake(t, active)

	// The callers' waits have ended: each label returns while its save is held.
	ended, end := context.WithCancel(t.Context())
	end()
	label := func(text string) <-chan wire.LeaseChange {
		result := make(chan wire.LeaseChange, 1)
		go func() { result <- book.label(ended, restoredWakeOwner, lease.Lease.ID, text) }()
		return result
	}
	first := label("first snapshot")
	older := receiveRestoredWake(t, attempts)
	if got := receiveRestoredWake(t, first); !got.Applied {
		t.Fatal(got)
	}
	if got := receiveRestoredWake(t, label("coalesced snapshot")); !got.Applied {
		t.Fatal(got)
	}
	book.mu.Lock()
	var line string
	if live := book.leases[lease.Lease.ID]; live != nil {
		line = live.Label
	}
	book.mu.Unlock()
	if line != "coalesced snapshot" {
		t.Fatalf("unwritten change did not take effect in memory: %q", line)
	}
	refused.Store(true)
	checked := make(chan error, 1)
	go func() { checked <- book.RecheckChecked(t.Context()) }()
	if err := receiveRestoredWake(t, checked); err != nil {
		t.Fatal(err)
	}
	if rows := book.Leases(); len(rows) != 0 {
		t.Fatalf("held file write delayed the revoke: %+v", rows)
	}
	closed := make(chan error, 1)
	go func() { closed <- host.Close() }()
	if err := receiveRestoredWake(t, closed); err != nil {
		t.Fatal(err)
	}
	receiveRestoredWake(t, stopping)
	select {
	case err := <-served:
		t.Fatalf("Serve returned before the counted save: %v", err)
	default:
	}
	close(resume)
	last := receiveRestoredWake(t, attempts)
	if err := receiveRestoredWake(t, served); err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 0 {
		t.Fatal("the superseded waiting snapshot was attempted")
	}
	var oldBook, lastBook persisted
	if err := json.Unmarshal(older, &oldBook); err != nil || len(oldBook.Leases) != 1 || oldBook.Leases[0].Label != "first snapshot" {
		t.Fatalf("old revision was not immutable: %q, %v", older, err)
	}
	if err := json.Unmarshal(last, &lastBook); err != nil || lastBook.Profile != leaseProfile || len(lastBook.Leases) != 0 {
		t.Fatalf("newest revision did not contain the revoke: %q, %v", last, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != string(last) {
		t.Fatalf("shutdown left different file contents: %q, %v", data, err)
	}
	var slowLines int
	for _, line := range log.records(t) {
		if line["msg"] == "Lease book save outlasted its caller's wait" {
			slowLines++
		}
	}
	if slowLines != 1 {
		t.Fatalf("one blocked save run recorded %d warnings", slowLines)
	}
}

func TestLeaseSaveWithoutHostWaitsForOwnAttempt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leases.json")
	book := cardBook(t, card(120*gib), BookOptions{Path: path})
	started, finish := make(chan struct{}), make(chan struct{})
	book.saves.write = func(string, []byte) {
		close(started)
		select {
		case <-finish:
		case <-t.Context().Done():
		}
		// Treat this attempt as a write failure without touching the file.
	}
	result := make(chan wire.AcquireResult, 1)
	go func() {
		result <- book.Acquire(t.Context(), restoredWakeOwner, &identity.Peer{}, instrument.Card0, gib, 0)
	}()
	receiveRestoredWake(t, started)
	if rows := book.Leases(); len(rows) != 1 {
		t.Fatalf("failed backing file attempt hid the in-memory lease: %+v", rows)
	}
	select {
	case got := <-result:
		t.Fatalf("standalone acquire returned before its attempt: %+v", got)
	default:
	}
	close(finish)
	if got := receiveRestoredWake(t, result); got.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatal(got)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed attempt unexpectedly wrote a Book: %v", err)
	}
}

func TestLeaseSaveCASPreservesBytesAtBookLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leases.json")
	legacyStage := path + ".writing"
	sentinel := []byte("legacy staging fixture")
	if err := os.WriteFile(legacyStage, sentinel, 0o600); err != nil {
		t.Fatal(err)
	}
	prefix := []byte(`{"profile":"` + leaseProfile + `","leases":[]}`)
	exact := append(prefix, bytes.Repeat([]byte(" "), maxBook-len(prefix)-1)...)
	exact = append(exact, '\n')
	writeLeaseFile(path, exact)
	// The attempted replacement outside the original read limit leaves
	// the bytes OpenBook accepts intact.
	writeLeaseFile(path, append(exact, ' '))
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, exact) {
		t.Fatalf("final Book length %d, want exact %d bytes: %v", len(data), len(exact), err)
	}
	if data, err := os.ReadFile(legacyStage); err != nil || !bytes.Equal(data, sentinel) {
		t.Fatalf("legacy staging fixture changed: %q, %v", data, err)
	}
	for _, file := range []string{path, path + ".lock"} {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		// Windows permissions are checked in the native fixture.
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s gave group or other access: %v", filepath.Base(file), info.Mode())
		}
	}
	if book, err := OpenBook(BookOptions{Path: path, Table: NewTable(card(120*gib), nil, time.Nanosecond)}); err != nil || len(book.Leases()) != 0 {
		t.Fatalf("exact-limit saved Book could not reopen: %v", err)
	}
}

// heldLockProbe is how long the test watches the held CAS lock keep the
// save waiting. A shorter probe only weakens the check.
const heldLockProbe = 100 * time.Millisecond

func TestLeaseSaveCASWaitsForCanonicalLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leases.json")
	book := cardBook(t, card(120*gib), BookOptions{Path: path})
	release, err := cas.LockContext(t.Context(), path, false)
	if err != nil {
		t.Fatal(err)
	}
	var released sync.Once
	unlock := func() { released.Do(release) }
	defer unlock()
	result := make(chan wire.AcquireResult, 1)
	go func() {
		result <- book.Acquire(t.Context(), restoredWakeOwner, &identity.Peer{}, instrument.Card0, gib, 0)
	}()
	for {
		book.mu.Lock()
		waiting := book.saves.running && book.saves.revision == 1 && book.saves.pending.revision == 0
		book.mu.Unlock()
		if waiting {
			break
		}
		select {
		case got := <-result:
			t.Fatalf("the lease save did not wait for the CAS lock: %+v", got)
		default:
		}
		if t.Context().Err() != nil {
			t.Fatal("the lease writer did not take its snapshot")
		}
		time.Sleep(time.Millisecond)
	}
	stillHeld := time.NewTimer(heldLockProbe)
	defer stillHeld.Stop()
	select {
	case got := <-result:
		t.Fatalf("the lease save returned with the CAS lock held: %+v", got)
	case <-stillHeld.C:
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the held lock allowed a Book file to appear: %v", err)
	}
	unlock()
	lease := receiveRestoredWake(t, result)
	if lease.Outcome != wire.AcquireOutcomeAcquired {
		t.Fatal(lease)
	}
	saved, err := OpenBook(BookOptions{Path: path, Table: NewTable(card(120*gib), nil, time.Nanosecond)})
	if err != nil {
		t.Fatal(err)
	}
	if rows := saved.Leases(); len(rows) != 1 || rows[0].ID != lease.Lease.ID {
		t.Fatalf("the shared save did not keep the acquired lease: %+v", rows)
	}
}
