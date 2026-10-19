package client

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/openabstractions/abstraction-identity/listen"
)

// A client bound to no endpoint refuses table and lease calls before any I/O.
func TestEmptyEndpointRefusesBeforeIO(t *testing.T) {
	c := NewWithTransport(listen.FrameClient{})
	called := false
	c.transport.Dialer = func(context.Context, string) (net.Conn, error) {
		called = true
		return nil, errors.New("unexpected dial")
	}
	if _, err := c.Resources(); err == nil {
		t.Fatal("table read without an endpoint")
	}
	if _, err := c.Renew("lease"); err == nil {
		t.Fatal("lease call without an endpoint")
	}
	if called {
		t.Fatal("a client without an endpoint dialed")
	}
}
