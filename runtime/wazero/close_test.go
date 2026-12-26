package wazero

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"

	"github.com/go-wasmcontainers/engine/runtime"
)

// heldCompile stops wazero inside CompileModule, on the first function of
// a guest, until release is closed: wazero asks the listener factory of
// the context for one listener per function before it compiles them.
type heldCompile struct {
	once             sync.Once
	entered, release chan struct{}
}

func (h *heldCompile) NewFunctionListener(d api.FunctionDefinition) experimental.FunctionListener {
	if d.GoFunction() == nil { // not the host modules, compiled under the lock
		h.once.Do(func() { close(h.entered); <-h.release })
	}
	return nil
}

// startHeld starts prog and returns once its compilation is in flight.
func startHeld(t *testing.T, e *Executor, prog string) (*heldCompile, <-chan error) {
	t.Helper()
	h := &heldCompile{entered: make(chan struct{}), release: make(chan struct{})}
	spec := runtime.Spec{FS: lower(t, prog), Path: "/bin/" + prog + ".wasm"}
	ctx := experimental.WithFunctionListenerFactory(context.Background(), h)
	res := make(chan error, 1)
	go func() {
		_, err := e.Start(ctx, spec)
		res <- err
	}()
	recv(t, h.entered)
	return h, res
}

func recv[T any](t *testing.T, c <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-c:
	case <-time.After(time.Minute):
		t.Fatal("timed out")
	}
	return v
}

func closing(e *Executor, ctx context.Context) <-chan error {
	c := make(chan error, 1)
	go func() { c <- e.Close(ctx) }()
	return c
}

// stillWaiting fails the test if Close has returned.
func stillWaiting(t *testing.T, c <-chan error) {
	t.Helper()
	select {
	case err := <-c:
		t.Errorf("Close returned (%v) while a module was compiling", err)
	case <-time.After(200 * time.Millisecond):
	}
}

func wantClosed(t *testing.T, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "executor closed") {
		t.Errorf("start = %v, want executor closed", err)
	}
}

// TestCloseWhileCompiling: Close waits for the compilations in flight
// (closing the compilation cache under one panics inside wazero), and
// their starts report that the executor is closed.
func TestCloseWhileCompiling(t *testing.T) {
	e := New(Options{})
	h1, s1 := startHeld(t, e, "hello")
	h2, s2 := startHeld(t, e, "greet")

	c1 := closing(e, context.Background())
	stillWaiting(t, c1)
	c2 := closing(e, context.Background())
	stillWaiting(t, c2)

	close(h1.release)
	wantClosed(t, recv(t, s1))
	stillWaiting(t, c1)

	close(h2.release)
	wantClosed(t, recv(t, s2))
	for _, c := range []<-chan error{c1, c2} {
		if err := recv(t, c); err != nil && !t.Failed() {
			t.Errorf("Close = %v", err)
		}
	}
	_, err := e.Start(context.Background(), runtime.Spec{FS: lower(t, "hello"), Path: "/bin/hello.wasm"})
	wantClosed(t, err)
}

// TestCloseDeadline: a Close whose context ends first says so and leaves
// the runtimes open under the compilation; a later Close finishes the job.
func TestCloseDeadline(t *testing.T) {
	e := New(Options{})
	h, s := startHeld(t, e, "hello")

	done, cancel := context.WithCancel(context.Background())
	cancel()
	if err := recv(t, closing(e, done)); !errors.Is(err, context.Canceled) {
		t.Errorf("Close = %v, want context.Canceled", err)
	}
	close(h.release)
	wantClosed(t, recv(t, s))
	if err := recv(t, closing(e, context.Background())); err != nil {
		t.Errorf("second Close = %v", err)
	}
}

// TestCloseIdle: with nothing compiling, Close does not depend on its
// context.
func TestCloseIdle(t *testing.T) {
	done, cancel := context.WithCancel(context.Background())
	cancel()
	for range 20 { // a select over two ready channels picks either
		e := New(Options{})
		h, s := startHeld(t, e, "hello")
		close(h.release)
		recv(t, s)
		if err := e.Close(done); err != nil {
			t.Fatalf("Close = %v", err)
		}
	}
}
