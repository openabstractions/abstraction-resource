package service

import (
	"context"
	"log/slog"

	cas "github.com/openabstractions/abstraction-cas/go"
)

type leaseSave struct {
	revision uint64
	data     []byte
}

// leaseSaveWork is protected by Book.mu. There is one attempt in progress
// and at most one waiting copy, always the newest full snapshot.
type leaseSaveWork struct {
	revision     uint64
	attempted    uint64
	pending      leaseSave
	running      bool
	changed      chan struct{}
	slow         bool
	slowRecorded bool
	write        func(string, []byte)
}

func (b *Book) queueSave(data []byte) {
	saves := &b.saves
	saves.revision++
	saves.pending = leaseSave{saves.revision, data}
	if !saves.running {
		saves.running = true
		go b.writeSaves()
	}
}

func (b *Book) writeSaves() {
	saves := &b.saves
	write := saves.write
	if write == nil {
		write = writeLeaseFile
	}
	for {
		b.mu.Lock()
		current := saves.pending
		saves.pending = leaseSave{}
		if current.revision == 0 {
			saves.running = false
			saves.endSlowRun()
			saves.notify()
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()
		write(b.path, current.data)
		b.mu.Lock()
		saves.attempted = current.revision
		saves.notify()
		b.mu.Unlock()
	}
}

func writeLeaseFile(path string, data []byte) {
	//unchecked: the Book keeps its in-memory state and never retries an unclear save
	_ = cas.ReplaceLimit(path, maxBook, data)
}

func (s *leaseSaveWork) nextChange() <-chan struct{} {
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

func (s *leaseSaveWork) notify() {
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

func (s *leaseSaveWork) endSlowRun() {
	if !s.running && !s.slowRecorded {
		s.slow = false
	}
}

func (b *Book) recordSlowSave() {
	saves := &b.saves
	if saves.slow || b.log == nil {
		return
	}
	saves.slow, saves.slowRecorded = true, true
	line := slog.NewRecord(b.now(), slog.LevelWarn, "Lease book save outlasted its caller's wait", 0)
	b.queueLeaseLog(line, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		saves.slowRecorded = false
		saves.endSlowRun()
	})
}

type bookRevision struct {
	save uint64
	wake uint64
}

func (b *Book) currentRevision() bookRevision {
	return bookRevision{save: b.saves.revision, wake: b.wake.revision}
}

// unlockAfterChanges joins the work this call caused. While a Host serves,
// it leaves the save to the counted writer.
func (b *Book) unlockAfterChanges(before bookRevision) {
	b.unlockAfterSave(context.Background(), before, false)
}

// unlockAfterSave is unlockAfterChanges for a mutation that can wait for its
// own save. While a Host serves, an ordinary mutation waits until its save is
// attempted or ctx ends. Check and expiry changes leave the save to the
// counted writer.
func (b *Book) unlockAfterSave(ctx context.Context, before bookRevision, ordinary bool) {
	after := b.currentRevision()
	waitAll := b.wakeHost == nil || b.wakeStopped
	if waitAll && after.wake != before.wake {
		b.waitOwnWakeLocked()
	}
	b.mu.Unlock()
	if before.save != after.save && (ordinary || waitAll) {
		if waitAll {
			ctx = context.Background()
		}
		b.waitSave(ctx, after.save)
	}
}

// waitSave waits until revision's save is attempted or ctx ends; an ended
// ctx records the slow save once per run.
func (b *Book) waitSave(ctx context.Context, revision uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.saves.attempted < revision {
		changed := b.saves.nextChange()
		b.mu.Unlock()
		select {
		case <-changed:
			b.mu.Lock()
		case <-ctx.Done():
			b.mu.Lock()
			if b.saves.attempted < revision {
				b.recordSlowSave()
			}
			return
		}
	}
}

func (b *Book) joinSavesLocked() {
	for b.saves.running {
		changed := b.saves.nextChange()
		b.mu.Unlock()
		<-changed
		b.mu.Lock()
	}
}
