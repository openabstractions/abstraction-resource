package service

import (
	"errors"
	"sort"
	"strconv"
	"sync"
	"time"
)

var errWakeHostStopped = errors.New("resource: wake host is stopping")

func (b *Book) startWakeHost(host *Host) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	host.wakeAdmission.Lock()
	defer host.wakeAdmission.Unlock()
	if host.closingWake() {
		return errWakeHostStopped
	}
	if b.wakeHost != nil {
		return errors.New("resource: lease book already has a serving host")
	}
	if b.wakeStopped {
		for _, live := range b.leases {
			if !live.held {
				live.restored = true
			}
		}
	}
	b.wakeHost, b.wakeStopped = host, false
	return nil
}

// wakeStopping is called under the Book lock. Close seals wake admission
// before it cancels the Host and lets its workers drain.
func (b *Book) wakeStopping() bool {
	return b.wakeStopped || b.wakeHost != nil && b.wakeHost.closingWake()
}

// finishWakeHost runs after the Host's workers have ended. The persisted
// leases keep their lifetimes, and a later Host needs fresh decisions.
func (b *Book) finishWakeHost(host *Host) {
	b.mu.Lock()
	if b.wakeHost != host {
		b.mu.Unlock()
		return
	}
	b.wakeStopped = true
	for id, live := range b.leases {
		if live.held && !live.recordOnly {
			delete(b.leases, id)
		}
	}
	b.wantWake(0, 0)
	b.mu.Unlock()
	host.leaseReports.wait()
	b.mu.Lock()
	if idle := b.borrowersIdle; idle != nil {
		b.mu.Unlock()
		<-idle
		b.mu.Lock()
	}
	for {
		b.waitOwnWakeLocked()
		b.joinSavesLocked()
		idle := b.records.draining()
		if idle == nil {
			break
		}
		b.mu.Unlock()
		<-idle
		b.mu.Lock()
	}
	b.wakeHost = nil
	b.mu.Unlock()
}

// The resource book owns the platform request. Compatibility hosts release
// connection-owned leases when their authenticated connection ends.

// An AwakeHold is one live wake hold as the book records it.
type AwakeHold struct {
	Lease   string
	Program string
	Account string
	Why     string
	Since   time.Time
}

// HoldAwake writes one connection-owned lease of resource awake and returns
// its id and the release that ends it. The caller has already decided
// ActionHold on ResourceAwake for this holder: this is the record, not the
// gate, and a host that calls it without deciding has granted a hold nobody
// permitted.
//
// The lease never expires on a clock. It ends when release is called, which
// the caller does when the holder's connection goes.
func (b *Book) HoldAwake(who Subject, why string) (string, func()) {
	id, release, _ := b.holdAwake(who, why, true)
	return id, release
}

// HoldAwakeChecked bridges a pre-authorized connection hold using its original
// subject. It waits for the system request without holding the Book lock.
// A failed request or a Host stop ends the new lease and returns an error.
func (b *Book) HoldAwakeChecked(who Subject, why string) (string, func(), error) {
	return b.holdAwake(who, why, false)
}

func (b *Book) holdAwake(who Subject, why string, recordOnly bool) (string, func(), error) {
	b.mu.Lock()
	host := b.wakeHost
	for removed := b.removals[ResourceAwake]; removed != nil; removed = b.removals[ResourceAwake] {
		var stopped <-chan struct{}
		if !recordOnly {
			if b.wakeHost != host || b.wakeStopping() {
				b.mu.Unlock()
				return "", func() {}, errWakeHostStopped
			}
			if host != nil {
				stopped = host.ctx.Done()
			}
		}
		b.mu.Unlock()
		select {
		case <-removed:
		case <-stopped:
		}
		b.mu.Lock()
	}
	if !recordOnly {
		if host != nil {
			host.wakeAdmission.Lock()
		}
		if b.wakeHost != host || b.wakeStopping() {
			if host != nil {
				host.wakeAdmission.Unlock()
			}
			b.mu.Unlock()
			return "", func() {}, errWakeHostStopped
		}
	}
	b.seq++
	now := b.now()
	live := &record{ID: "awake-" + strconv.FormatUint(b.seq, 10), Resource: ResourceAwake,
		Program: who.Program, Account: who.Account, Grant: AwakeRight, Detail: oneLine(why),
		Since: now, RenewBy: now, held: true, recordOnly: recordOnly}
	b.leases[live.ID] = live
	if !recordOnly && host != nil {
		host.wakeAdmission.Unlock()
	}
	request := &b.wake.system
	ready := request.release != nil && request.err == nil && !request.ending
	var pending *wakeHoldAttempt
	if !recordOnly && b.keepSystemAwake != nil && !ready {
		pending = &wakeHoldAttempt{}
		if b.wake.holds == nil {
			b.wake.holds = make(map[string]*wakeHoldAttempt)
		}
		b.wake.holds[live.ID] = pending
	}
	b.syncAwake()
	if !recordOnly {
		var err error
		if pending != nil {
			err = b.waitSystemHold(live, host, pending)
			delete(b.wake.holds, live.ID)
		} else if b.wakeStopping() {
			err = errWakeHostStopped
		} else if b.keepSystemAwake == nil && b.wakeHost != nil {
			err = errWakeUnavailable
		}
		if err != nil {
			delete(b.leases, live.ID)
			b.syncAwake()
			if host == nil {
				b.waitOwnWakeLocked()
			}
			b.mu.Unlock()
			return "", func() {}, err
		}
	}
	b.waitOwnWakeLocked()
	b.mu.Unlock()
	b.record(auditRecord{Event: "acquired", Asker: who.Program, Lease: live.ID,
		Resource: ResourceAwake, Answer: "acquired"})
	var once sync.Once
	return live.ID, func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.leases, live.ID)
			b.syncAwake()
			b.waitOwnWakeLocked()
			b.mu.Unlock()
			b.record(auditRecord{Event: "released", Asker: who.Program, Lease: live.ID,
				Resource: ResourceAwake, Answer: "released"})
		})
	}, nil
}

func (b *Book) waitSystemHold(live *record, host *Host, pending *wakeHoldAttempt) error {
	var stopped <-chan struct{}
	if host != nil {
		stopped = host.ctx.Done()
	}
	for {
		if b.wakeHost != host || b.wakeStopping() || b.leases[live.ID] != live {
			return errWakeHostStopped
		}
		if pending.done {
			if pending.err != nil {
				return pending.err
			}
			w := &b.wake.system
			if w.release != nil && !w.ending {
				return nil
			}
		}
		changed := b.nextWakeChange()
		b.mu.Unlock()
		select {
		case <-changed:
		case <-stopped:
		}
		b.mu.Lock()
	}
}

// AwakeHolds is who holds the machine awake now, oldest first. It is the one
// answer every reader of the wake hold reads, the command line and the Panel
// alike, because it is the table's awake rows.
func (b *Book) AwakeHolds() []AwakeHold {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []AwakeHold{}
	for _, live := range b.leases {
		if live.Resource != ResourceAwake {
			continue
		}
		out = append(out, AwakeHold{Lease: live.ID, Program: live.Program, Account: live.Account,
			Why: live.Detail, Since: live.Since})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Since.Equal(out[j].Since) {
			return out[i].Since.Before(out[j].Since)
		}
		return out[i].Lease < out[j].Lease
	})
	return out
}
