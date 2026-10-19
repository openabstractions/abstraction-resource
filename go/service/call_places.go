package service

import (
	"errors"
	"sync"

	identity "github.com/openabstractions/abstraction-identity"
)

type leaseCallClass uint8

const (
	recordCall leaseCallClass = iota
	readingCall
	observeCall
)

type leaseCallPool struct {
	limit, perApp int
	running       int
	apps          map[Subject]int
	refusing      bool
	err           error
}

type leaseCallPlaces struct {
	mu     sync.Mutex
	pools  [3]leaseCallPool
	report func(error)
}

func newLeaseCallPlaces(report func(error)) *leaseCallPlaces {
	return &leaseCallPlaces{report: report, pools: [3]leaseCallPool{
		recordCall:  {limit: 16, perApp: 12, apps: make(map[Subject]int), err: errors.New("resource: record call places full")},
		readingCall: {limit: 4, perApp: 3, apps: make(map[Subject]int), err: errors.New("resource: reading call places full")},
		// Watch owns the overall limit for waiting observations.
		observeCall: {perApp: 24, apps: make(map[Subject]int), err: errors.New("resource: app observation wait places full")},
	}}
}

// firstRefusal marks one contiguous run under leaseCallPlaces.mu.
func (p *leaseCallPool) firstRefusal() bool {
	if p.refusing {
		return false
	}
	p.refusing = true
	return true
}

func (p *leaseCallPlaces) reportFirst(first bool, err error) {
	if first && p.report != nil {
		p.report(err)
	}
}

// leaseCall owns the extra place for one framed call. The same owner spans its
// typed method, response, and any handler error report.
type leaseCall struct {
	places  *leaseCallPlaces
	release func()
}

func (c *leaseCall) take(kind leaseCallClass, who Subject) bool {
	if app, ok := identity.BoxAppSubject(who.Program); ok {
		who.Program = app
	}
	places := c.places
	pool := &places.pools[kind]
	places.mu.Lock()
	if (pool.limit > 0 && pool.running >= pool.limit) || pool.apps[who] >= pool.perApp {
		// An Observe over its app's quota can still answer on its own
		// immediate read. Report only if that call returns unavailable.
		first := kind != observeCall && pool.firstRefusal()
		places.mu.Unlock()
		places.reportFirst(first, pool.err)
		return false
	}
	pool.running++
	pool.apps[who]++
	pool.refusing = false
	places.mu.Unlock()
	c.release = func() {
		places.mu.Lock()
		defer places.mu.Unlock()
		pool.running--
		pool.apps[who]--
		if pool.apps[who] == 0 {
			delete(pool.apps, who)
		}
	}
	return true
}

func (c *leaseCall) reportObserveBusy() {
	places := c.places
	pool := &places.pools[observeCall]
	places.mu.Lock()
	first := pool.firstRefusal()
	places.mu.Unlock()
	places.reportFirst(first, pool.err)
}

func (c *leaseCall) done() {
	release := c.release
	c.release = nil
	if release != nil {
		release()
	}
}
