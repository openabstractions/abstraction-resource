package service

import (
	"errors"
	"fmt"
)

var errWakeUnavailable = errors.New("resource: platform wake request did not start")

type wakeRequest struct {
	wanted   int
	release  func()
	starting bool
	ending   bool
	tried    uint64
	started  uint64
	err      error
	settled  uint64
	refused  bool
	recorded bool
}

type wakeHoldAttempt struct {
	attempt uint64
	done    bool
	err     error
}

type wakeWork struct {
	system, display wakeRequest
	holds           map[string]*wakeHoldAttempt
	revision        uint64
	changed         chan struct{}
}

// wantWake records the current lease projection under Book.mu. Each
// platform operation is counted in its request before its goroutine starts.
func (b *Book) wantWake(system, display int) {
	b.wake.system.wanted, b.wake.display.wanted = system, display
	b.wake.revision++
	b.planWake()
}

func (b *Book) planWake() {
	w := &b.wake
	system, display := &w.system, &w.display
	b.maybeStartWake(system, b.keepSystemAwake, "system wake")
	b.maybeStartWake(display, b.keepAwake, "wake")

	// A display request that is being replaced by a system request stays
	// until the system request has started or failed; its own outcome ends
	// the overlap.
	replaceSystem := display.wanted > 0 && display.starting
	replaceDisplay := system.wanted > 0 && system.starting && display.release != nil && display.wanted == 0
	b.maybeReleaseWake(system, replaceSystem)
	b.maybeReleaseWake(display, replaceDisplay)
	b.notifyWake()
}

func (b *Book) maybeStartWake(request *wakeRequest, keep func(string) (func(), error), kind string) {
	if request.starting || request.ending || request.release != nil ||
		request.tried == b.wake.revision || keep == nil {
		return
	}
	wanted := request.wanted
	system := request == &b.wake.system
	if system {
		for _, hold := range b.wake.holds {
			if hold.attempt == 0 {
				wanted++
			}
		}
	}
	if wanted == 0 {
		return
	}
	host := b.wakeHost
	if host != nil {
		host.wakeAdmission.Lock()
		defer host.wakeAdmission.Unlock()
	}
	if b.wakeStopping() {
		return
	}
	request.starting = true
	request.wanted = wanted
	request.tried = b.wake.revision
	request.started++
	if system {
		for _, hold := range b.wake.holds {
			if hold.attempt == 0 {
				hold.attempt = request.started
			}
		}
	}
	why := fmt.Sprintf("%d %s lease(s) of abstraction.resource", request.wanted, kind)
	go func() {
		b.mu.Lock()
		b.mu.Unlock()
		release, err := keep(why)
		if release == nil && err == nil {
			err = errWakeUnavailable
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		request.starting = false
		request.err, request.release = err, release
		if system {
			for _, hold := range b.wake.holds {
				if hold.attempt == request.started {
					hold.done, hold.err = true, err
				}
			}
		}
		if err != nil {
			b.recordWakeRefusal(request, err)
		} else if !request.recorded {
			request.refused = false
		}
		b.planWake()
	}()
}

func (b *Book) maybeReleaseWake(request *wakeRequest, replacing bool) {
	if request.starting || request.ending {
		return
	}
	if request.release != nil && (request.wanted == 0 || request.err != nil) {
		if replacing {
			return
		}
		request.ending = true
		release := request.release
		go func() {
			b.mu.Lock()
			b.mu.Unlock()
			release()
			b.mu.Lock()
			defer b.mu.Unlock()
			request.release, request.ending = nil, false
			b.planWake()
		}()
		return
	}
	if request.wanted == 0 && !request.recorded {
		request.refused = false
	}
	request.settled = b.wake.revision
}

func (b *Book) recordWakeRefusal(request *wakeRequest, err error) {
	if request.refused || b.log == nil {
		return
	}
	request.refused, request.recorded = true, true
	b.queueRecordAfter(auditRecord{Event: "refused", Resource: ResourceAwake, Answer: oneLine("platform: " + err.Error())}, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		request.recorded = false
		if request.err == nil || request.wanted == 0 {
			request.refused = false
		}
		b.notifyWake()
	})
}

func (b *Book) notifyWake() {
	if b.wake.changed != nil {
		close(b.wake.changed)
		b.wake.changed = nil
	}
}

func (b *Book) nextWakeChange() <-chan struct{} {
	if b.wake.changed == nil {
		b.wake.changed = make(chan struct{})
	}
	return b.wake.changed
}

func (b *Book) waitWakeLocked(done func() bool) {
	for !done() {
		changed := b.nextWakeChange()
		b.mu.Unlock()
		<-changed
		b.mu.Lock()
	}
}

func (b *Book) waitOwnWakeLocked() {
	if b.wakeHost != nil && !b.wakeStopped {
		return
	}
	revision := b.wake.revision
	b.waitWakeLocked(func() bool {
		return b.wake.system.settled >= revision && b.wake.display.settled >= revision &&
			!b.wake.system.recorded && !b.wake.display.recorded
	})
}

func (b *Book) waitUnneededWake() {
	b.mu.Lock()
	defer b.mu.Unlock()
	unneeded := func(w *wakeRequest) bool {
		return w.wanted == 0 && (w.starting || w.ending || w.release != nil)
	}
	b.waitWakeLocked(func() bool {
		return !unneeded(&b.wake.system) && !unneeded(&b.wake.display)
	})
}
