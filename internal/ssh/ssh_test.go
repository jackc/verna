package ssh

import (
	"testing"

	cryptossh "golang.org/x/crypto/ssh"
)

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
