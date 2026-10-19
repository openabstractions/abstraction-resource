package service

import "strings"

// WaitingHeldBy begins the waiting word resource registers in job's
// waiting-word catalogue for an acquire that waits on a holder's yield: the
// family card, then the word held_by (JOB-A15, RES-L8). Resource owns the
// word; job prints it.
const WaitingHeldBy = "card:held_by:"

// WaitingAnotherApp is the word a waiting app reads: it sees that another
// app holds the card and never which one. The Panel's Device page names the
// holder (RES-L8; architect rulings 2026-11-22 RESOURCE-TABLE-PUSH and
// 2026-11-24 item 44.3).
const WaitingAnotherApp = WaitingHeldBy + "another-app"

// A waitingWord is the word shared by every Acquire of one asker on one pool
// that is in its ask loop, and how many such Acquires there are: the word
// stays while any of them still waits.
type waitingWord struct {
	word    string
	waiters int
}

// waitingKey names one asker's wait on one pool.
func waitingKey(who Subject, pool string) string {
	return who.Program + "\x00" + who.Account + "\x00" + pool
}

// Waiting is the waiting word of who's acquire of resource while it waits on
// another holder's yield: card:held_by:another-app. It is empty when no
// acquire of who waits on that resource's pool, and while every holder asked
// is who itself. The word is set when a yield request goes to another
// holder and removed when the last waiting acquire of who on that pool
// returns, so a release clears it with the grant that follows, with no
// timer. Only card resources carry the word (JOB-A15, RES-L8).
func (b *Book) Waiting(who Subject, resource string) string {
	key := waitingKey(who, b.table.poolOf(resource))
	b.mu.Lock()
	defer b.mu.Unlock()
	if w := b.words[key]; w != nil {
		return w.word
	}
	return ""
}

// enterWaitingLocked counts one more Acquire of who on resource's pool in
// its ask loop. The caller holds the lock.
func (b *Book) enterWaitingLocked(who Subject, resource string) {
	key := waitingKey(who, b.table.poolOf(resource))
	if b.words == nil {
		b.words = map[string]*waitingWord{}
	}
	w := b.words[key]
	if w == nil {
		w = &waitingWord{}
		b.words[key] = w
	}
	w.waiters++
}

// leaveWaitingLocked counts one Acquire of who on resource's pool out of its
// ask loop and removes the word with the last one. The caller holds the
// lock.
func (b *Book) leaveWaitingLocked(who Subject, resource string) {
	key := waitingKey(who, b.table.poolOf(resource))
	w := b.words[key]
	if w == nil {
		return
	}
	if w.waiters--; w.waiters <= 0 {
		delete(b.words, key)
	}
}

// noteWaiting records that who's acquire of resource now waits on holder.
// A yield request to who's own other lease names nobody else and leaves the
// word as it was.
func (b *Book) noteWaiting(who Subject, resource string, holder Subject) {
	b.mu.Lock()
	b.noteWaitingLocked(who, resource, holder)
	b.mu.Unlock()
}

// noteWaitingLocked is noteWaiting for a caller that holds the lock.
func (b *Book) noteWaitingLocked(who Subject, resource string, holder Subject) {
	if !strings.HasPrefix(resource, cardPrefix) || holder.same(who) {
		return
	}
	if w := b.words[waitingKey(who, b.table.poolOf(resource))]; w != nil {
		w.word = WaitingAnotherApp
	}
}
