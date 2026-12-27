package wazero

import (
	"context"
	"testing"
)

// TestCloseIdle: with nothing compiling, Close does not depend on its
// context. It lives in the file that sorts first: without that property a
// Close of an idle executor waits for ever, and this has to say so before
// another test hangs on it.
func TestCloseIdle(t *testing.T) {
	done, cancel := context.WithCancel(context.Background())
	cancel()
	e := New(Options{})
	h, s := startHeld(t, e, "hello")
	close(h.release)
	if err := recv(t, s); err != nil {
		t.Fatalf("Start = %v", err)
	}
	if err := e.Close(done); err != nil {
		t.Fatalf("Close = %v", err)
	}
}
