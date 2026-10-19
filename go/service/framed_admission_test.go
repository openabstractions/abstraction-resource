package service

import (
	"context"
	"errors"
	"fmt"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/go/testwait"
	"github.com/openabstractions/abstraction-identity/listen"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

type admissionFixtureListener struct {
	connections chan listen.Conn
	closed      chan struct{}
	once        sync.Once
}

func (l *admissionFixtureListener) Accept() (listen.Conn, error) {
	select {
	case c := <-l.connections:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *admissionFixtureListener) Close() error { l.once.Do(func() { close(l.closed) }); return nil }

type admissionFixtureConnection struct {
	reading, closed     chan struct{}
	readOnce, closeOnce sync.Once
	// deadlines makes the connection keep the deadlines it is given, as a
	// real one does; the others wait for their close.
	deadlines bool
	mu        sync.Mutex
	deadline  time.Time
}

func newAdmissionFixtureConnection() *admissionFixtureConnection {
	return &admissionFixtureConnection{reading: make(chan struct{}), closed: make(chan struct{})}
}
func (c *admissionFixtureConnection) Read([]byte) (int, error) {
	c.readOnce.Do(func() { close(c.reading) })
	c.mu.Lock()
	deadline := c.deadline
	c.mu.Unlock()
	if !c.deadlines || deadline.IsZero() {
		<-c.closed
		return 0, io.ErrClosedPipe
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-c.closed:
		return 0, io.ErrClosedPipe
	case <-timer.C:
		return 0, os.ErrDeadlineExceeded
	}
}
func (c *admissionFixtureConnection) setDeadline(at time.Time) error {
	c.mu.Lock()
	c.deadline = at
	c.mu.Unlock()
	return nil
}
func (*admissionFixtureConnection) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func (c *admissionFixtureConnection) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}
func (*admissionFixtureConnection) Bind() (*identity.Binding, error) {
	return nil, errors.New("fixture handshake not complete")
}
func (c *admissionFixtureConnection) SetDeadline(at time.Time) error     { return c.setDeadline(at) }
func (c *admissionFixtureConnection) SetReadDeadline(at time.Time) error { return c.setDeadline(at) }

// Callers that cannot be named share one caller per listener. That caller
// has the room every caller has: a connection it opens is read while its
// room holds, each further one is read only to be answered busy up to
// listen.CallerShare() at once, and the one after those is closed unread.
// A refused connection that sends nothing is ended at FirstRequest and
// gives its place back. Callers that cannot be named on another listener
// keep their own room.
func TestHostListenerBoundsUnidentifiedConnections(t *testing.T) {
	const room = 8
	// FirstRequest bounds how long a refused connection may stay silent; the
	// connections inside the room keep no deadline, so only the refused ones
	// end.
	const firstRequest = 50 * time.Millisecond
	restore := listen.LimitCallerRoom(room)
	end, stop := testwait.Context(t)
	defer stop()
	var joins []func()
	t.Cleanup(func() {
		for i := len(joins) - 1; i >= 0; i-- {
			joins[i]()
		}
		restore()
	})
	start := func() func(deadlines bool) *admissionFixtureConnection {
		ctx, cancel := context.WithCancel(t.Context())
		l := &admissionFixtureListener{connections: make(chan listen.Conn), closed: make(chan struct{})}
		h := &Host{listener: listen.SessionsWithParkedWait(l, listen.SessionOptions{FirstRequest: firstRequest}), ctx: ctx, cancel: cancel}
		done := make(chan error, 1)
		go func() { done <- h.Serve(ctx) }()
		var offered []*admissionFixtureConnection
		joins = append(joins, func() {
			for _, c := range offered {
				c.Close()
			}
			cancel()
			h.Close()
			// t.Context has ended by now; the join waits until the test's deadline.
			join, stop := context.WithDeadline(context.Background(), testwait.Deadline(t))
			defer stop()
			select {
			case <-done:
			case <-join.Done():
				t.Error("the host never joined")
			}
		})
		return func(deadlines bool) *admissionFixtureConnection {
			t.Helper()
			c := newAdmissionFixtureConnection()
			c.deadlines = deadlines
			select {
			case l.connections <- c:
			case <-end.Done():
				t.Fatal("host stopped accepting")
			}
			offered = append(offered, c)
			return c
		}
	}
	offer := start()
	for i := range room {
		testwait.For(t, fmt.Sprintf("connection %d within the caller's room was never read", i+1), offer(false).reading)
	}
	// The refused ones are held open past their deadline until the one
	// after them is offered: the fixture keeps their reads waiting until
	// the test lets them keep deadlines.
	var refused []*admissionFixtureConnection
	for i := range listen.CallerShare() {
		c := offer(false)
		testwait.For(t, fmt.Sprintf("refused connection %d was never read to be answered busy", i+1), c.reading)
		refused = append(refused, c)
	}
	past := offer(false)
	select {
	case <-past.closed:
	case <-past.reading:
		t.Fatalf("a connection past %d held and %d busy was read: the caller's room bounds nothing", room, listen.CallerShare())
	case <-end.Done():
		t.Fatal("a connection past the caller's room was neither closed nor read")
	}
	other := start()(false)
	testwait.For(t, "an unnamed caller on another listener was not read while the first listener's caller was full", other.reading)
	// A refused connection that keeps its deadline and sends nothing is
	// ended at FirstRequest, and its place is read again.
	for _, c := range refused {
		c.Close()
	}
	// A place comes back once the closed connection's read returns; until
	// then a new connection is closed unread.
	read := func(deadlines bool, what string) *admissionFixtureConnection {
		t.Helper()
		for {
			c := offer(deadlines)
			select {
			case <-c.reading:
				return c
			case <-c.closed:
			case <-end.Done():
				t.Fatal(what)
			}
		}
	}
	silent := read(true, "a freed place was never reused")
	testwait.For(t, "a refused connection that sent nothing was not ended at FirstRequest", silent.closed)
	read(false, "the place of the ended connection was never given back")
}
