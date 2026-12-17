package ssh

import (
	"io"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	cryptossh "golang.org/x/crypto/ssh"
)

type keepAliveConn struct {
	cryptossh.Conn
	t        *testing.T
	requests atomic.Int32
	closed   bool
}

func (c *keepAliveConn) SendRequest(name string, reply bool, payload []byte) (bool, []byte, error) {
	if name != "keepalive@openssh.com" || !reply || len(payload) != 0 {
		c.t.Errorf("unexpected request %q reply=%v payload=%q", name, reply, payload)
	}
	if c.requests.Add(1) == 3 {
		return false, nil, io.EOF
	}
	return false, nil, nil
}

func (c *keepAliveConn) Close() error {
	c.closed = true
	return nil
}

func TestKeepAliveSharedTransport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := &keepAliveConn{t: t}
		root := newClient(&cryptossh.Client{Conn: conn})
		lease, err := root.Retain()
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(keepAliveInterval + time.Second)
		synctest.Wait()
		if conn.requests.Load() != 1 {
			t.Fatalf("got %d keepalives for two leases", conn.requests.Load())
		}
		root.Close()
		time.Sleep(keepAliveInterval)
		synctest.Wait()
		if conn.requests.Load() != 2 || conn.closed {
			t.Fatal("first close stopped the transport or a negative reply stopped keepalives")
		}
		lease.Close()
		time.Sleep(2 * keepAliveInterval)
		synctest.Wait()
		if !conn.closed || conn.requests.Load() != 2 {
			t.Fatal("keepalives outlived the final lease")
		}
	})
}

func TestKeepAliveStopsOnTransportError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := &keepAliveConn{t: t}
		client := newClient(&cryptossh.Client{Conn: conn})
		defer client.Close()
		time.Sleep(5 * keepAliveInterval)
		synctest.Wait()
		if conn.requests.Load() != 3 {
			t.Fatalf("got %d requests, want 3 through transport error", conn.requests.Load())
		}
	})
}

func TestRetainedClientClosesTransportAfterFinalLease(t *testing.T) {
	closeCalls := 0
	shared := &sharedClient{
		// Retain checks that a transport is present, but these lease semantics
		// do not require opening sessions.
		client: &cryptossh.Client{},
		refs:   1,
		close: func() error {
			closeCalls++
			return nil
		},
	}
	root := &Client{shared: shared}
	command, err := root.Retain()
	if err != nil {
		t.Fatal(err)
	}
	if shared.refs != 2 {
		t.Fatalf("reference count = %d, want 2", shared.refs)
	}

	if err := command.Close(); err != nil {
		t.Fatal(err)
	}
	if closeCalls != 0 {
		t.Fatal("command lease closed the retained transport")
	}
	if shared.refs != 1 {
		t.Fatalf("reference count = %d, want 1", shared.refs)
	}

	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if closeCalls != 1 {
		t.Fatalf("transport close calls = %d, want 1", closeCalls)
	}
	if shared.refs != 0 {
		t.Fatalf("reference count = %d, want 0", shared.refs)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if closeCalls != 1 {
		t.Fatalf("repeated lease close closed transport %d times", closeCalls)
	}
}

func TestRetainClosedClientFails(t *testing.T) {
	client := &Client{}
	if _, err := client.Retain(); err == nil {
		t.Fatal("expected retaining an uninitialized client to fail")
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
}
