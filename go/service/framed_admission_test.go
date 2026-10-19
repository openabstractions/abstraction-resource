package service

import (
	"context"
	"errors"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/go/testwait"
	"github.com/openabstractions/abstraction-identity/listen"
	"io"
	"net"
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
}

func newAdmissionFixtureConnection() *admissionFixtureConnection {
	return &admissionFixtureConnection{reading: make(chan struct{}), closed: make(chan struct{})}
}
func (c *admissionFixtureConnection) Read([]byte) (int, error) {
	c.readOnce.Do(func() { close(c.reading) })
	<-c.closed
	return 0, io.ErrClosedPipe
}
func (*admissionFixtureConnection) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func (c *admissionFixtureConnection) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}
func (*admissionFixtureConnection) Bind() (*identity.Binding, error) {
	return nil, errors.New("fixture handshake not complete")
}
func (*admissionFixtureConnection) SetDeadline(time.Time) error     { return nil }
func (*admissionFixtureConnection) SetReadDeadline(time.Time) error { return nil }

// Connections whose caller is not yet known are bounded by the host's
// listener: it reads the first header of at most twice its sessions at once
// and closes any further connection, and a closed one frees its place.
func TestHostListenerBoundsUnidentifiedConnections(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	end, stop := testwait.Context(t)
	defer stop()
	l := &admissionFixtureListener{connections: make(chan listen.Conn), closed: make(chan struct{})}
	h := &Host{listener: listen.SessionsWithParkedWait(l, listen.SessionOptions{}), ctx: ctx, cancel: cancel}
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx) }()
	var held []*admissionFixtureConnection
	t.Cleanup(func() {
		for _, c := range held {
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
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		testwait.For(t, what, ch)
	}
	offer := func() *admissionFixtureConnection {
		t.Helper()
		c := newAdmissionFixtureConnection()
		select {
		case l.connections <- c:
		case <-end.Done():
			t.Fatal("host stopped accepting")
		}
		return c
	}
	for range 2 * listen.DefaultMaxSessions {
		c := offer()
		wait(c.reading, "a connection within the bound was never read")
		held = append(held, c)
	}
	wait(offer().closed, "a connection past the bound was not closed")
	held[0].Close()
	// The closed connection's place frees once its read returns.
	for {
		c := offer()
		select {
		case <-c.reading:
			held = append(held, c)
			return
		case <-c.closed:
		case <-end.Done():
			t.Fatal("a freed place was never reused")
		}
	}
}
