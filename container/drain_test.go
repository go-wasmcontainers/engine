package container

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/go-wasmcontainers/engine/internal/testutil"
	"github.com/go-wasmcontainers/engine/netdriver"
	"github.com/go-wasmcontainers/engine/portmap"
	"github.com/go-wasmcontainers/engine/runtime"
	"github.com/go-wasmcontainers/engine/runtime/wazero"
)

// replyExec is a guest that answers its first client on port 80 with size
// bytes and ends by itself, the reply still on its way out.
type replyExec struct {
	runtime.Executor
	size  int
	drain time.Duration
	ready chan struct{}
}

type replyProc struct {
	runtime.Process
	done  chan struct{}
	drain time.Duration
}

func (p replyProc) Wait() runtime.Result {
	<-p.done
	return runtime.Result{DrainUntil: time.Now().Add(p.drain)}
}

func (p replyProc) Kill() {}

func (e replyExec) Start(ctx context.Context, s runtime.Spec) (runtime.Process, error) {
	ln, err := s.Net.Listen(ctx, "tcp", 80)
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		ln.Close()
		started := make(chan struct{})
		go func() {
			close(started)
			c.Write(bytes.Repeat([]byte("a"), e.size))
			c.Close()
		}()
		<-started
		close(done)
	}()
	close(e.ready)
	return replyProc{done: done, drain: e.drain}, nil
}

// publish runs a replyExec container with port 80 published and returns the
// client's connection to it.
func publish(t *testing.T, size int, drain time.Duration) (*Manager, *Container, net.Conn) {
	t.Helper()
	e := wazero.New(wazero.Options{CompilationCache: testutil.CompilationCache()})
	t.Cleanup(func() { e.Close(context.Background()) })
	x := replyExec{e, size, drain, make(chan struct{})}
	d, err := netdriver.NewLocal(netip.MustParsePrefix("10.78.0.0/24"))
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(Options{Executor: x, Ports: portmap.OS{},
		Network: func(ctx context.Context, _, name string, _ []string) (netdriver.Endpoint, error) {
			return d.Attach(ctx, name)
		}})
	spec, err := portmap.ParseSpecs([]string{"127.0.0.1::80"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := m.Create(CreateOptions{Name: "reply", Lower: image(t), Config: Config{Entrypoint: []string{"probe"}, Ports: spec,
		Networks: []Attachment{{Network: "open"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(context.Background(), c.ID()); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	b := c.ports.Ports()[portmap.Key{Port: 80, Proto: "tcp"}][0]
	c.mu.Unlock()
	conn, err := net.Dial("tcp", netip.AddrPortFrom(b.Addr(), b.HostPort).String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return m, c, conn
}

func exitWithin(t *testing.T, m *Manager, c *Container, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	if _, err := m.Wait(ctx, c.ID(), WaitNotRunning); err != nil {
		t.Fatalf("no exit within %v: %v", d, err)
	}
}

// The ports of a container that ended by itself are closed only once what it
// wrote has been copied out.
func TestPublishedReplyArrivesWhole(t *testing.T) {
	const size = 32 << 20
	_, _, conn := publish(t, size, time.Minute)
	time.Sleep(200 * time.Millisecond) // the guest has ended, the client has read nothing
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	n, err := io.Copy(io.Discard, conn)
	if n != size || err != nil {
		t.Fatalf("got %d of %d bytes, %v", n, size, err)
	}
}

// A client that never reads does not hold the exit past the deadline.
func TestDrainIsBounded(t *testing.T) {
	m, c, _ := publish(t, 32<<20, 200*time.Millisecond)
	exitWithin(t, m, c, 5*time.Second)
}

// Nor at all once the container is made to end.
func TestKillEndsADrain(t *testing.T) {
	m, c, _ := publish(t, 32<<20, time.Hour)
	time.Sleep(200 * time.Millisecond)
	if err := m.Kill(c.ID()); err != nil {
		t.Fatal(err)
	}
	exitWithin(t, m, c, 5*time.Second)
}
