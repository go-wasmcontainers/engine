package network

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-wasmcontainers/engine/netdriver"
)

// turning is a confined driver whose Remote answer can change after the
// attach. Once reenter is set, Remote takes its own lock and calls back into
// the manager, so a caller that held the manager's lock while asking would
// deadlock. It is set after AddDriverWith, which does ask under that lock.
type turning struct {
	l               *netdriver.Local
	m               *Manager
	mu              *sync.Mutex
	remote, reenter *atomic.Bool
}

func (turning) EgressEnabled() bool { return false }
func (turning) Close() error        { return nil }
func (d turning) Remote() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.reenter.Load() {
		d.m.Get("class")
	}
	return d.remote.Load()
}
func (d turning) Attach(ctx context.Context, n string) (netdriver.Endpoint, error) {
	return d.l.Attach(ctx, n)
}

// engine#96 item 1: an endpoint sealed before its driver turned Remote is
// refused at every operation that can reach out, and the sockets it already
// had are closed by the first such operation.
func TestInternalRefusesADriverTurnedRemoteAfterAttach(t *testing.T) {
	m, _, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	d := turning{localDriver(t), m, &sync.Mutex{}, &atomic.Bool{}, &atomic.Bool{}}
	if _, err := m.AddDriverWith("class", "turning", d, true); err != nil {
		t.Fatal(err)
	}
	d.reenter.Store(true)
	ctx := ctx5(t)
	ep, err := m.Attach(ctx, "class", "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Detach()
	self := netip.AddrPortFrom(ep.Addr(), 80)
	l, err := ep.Listen(ctx, "tcp", 80)
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			accepted <- c
		}
	}()
	conn, err := ep.Dial(ctx, "tcp", self)
	if err != nil {
		t.Fatal(err)
	}
	var peer net.Conn
	select {
	case peer = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("not accepted")
	}
	pc, err := ep.ListenPacket(ctx, "udp", 53)
	if err != nil {
		t.Fatal(err)
	}

	// An operation that is wrongly let through must fail the test, not block
	// it: every socket that can wait gets a deadline.
	for _, s := range []interface{ SetDeadline(time.Time) error }{conn, peer, pc} {
		if err := s.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
	}

	d.remote.Store(true)
	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrEgress) || !errors.Is(err, syscall.ENETUNREACH) {
			t.Errorf("%s: %v", what, err)
		}
	}
	_, err = conn.Write([]byte("x"))
	refused("write on an open conn", err)
	_, err = ep.Resolve(ctx, "a")
	refused("resolve", err)
	_, err = ep.Dial(ctx, "tcp", self)
	refused("dial", err)
	_, err = ep.Listen(ctx, "tcp", 81)
	refused("listen", err)
	_, err = ep.ListenPacket(ctx, "udp", 54)
	refused("listen packet", err)
	_, err = pc.WriteTo([]byte("x"), net.UDPAddrFromAddrPort(self))
	refused("datagram send", err)
	_, _, err = pc.ReadFrom(make([]byte, 1))
	refused("datagram receive", err)
	_, err = peer.Read(make([]byte, 1))
	refused("read on an accepted conn", err)
	if t.Failed() {
		t.FailNow() // the Accept below would wait on a listener left open
	}

	// The sockets were closed, not merely refused: they stay dead when the
	// driver turns back, while a new dial is judged afresh.
	d.remote.Store(false)
	if _, err := conn.Write([]byte("x")); err == nil {
		t.Error("the conn survived")
	}
	if _, err := l.Accept(); err == nil {
		t.Error("the listener survived")
	}
	if _, err := ep.Resolve(ctx, "a"); err != nil {
		t.Errorf("resolve once local again: %v", err)
	}
}

// Resolve alone, with no socket operation before it, closes what was open.
func TestInternalRemoteDriverDialClosesOpenSockets(t *testing.T) {
	m, _, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	d := turning{localDriver(t), m, &sync.Mutex{}, &atomic.Bool{}, &atomic.Bool{}}
	if _, err := m.AddDriverWith("class", "turning", d, true); err != nil {
		t.Fatal(err)
	}
	d.reenter.Store(true)
	ctx := ctx5(t)
	ep, err := m.Attach(ctx, "class", "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Detach()
	l, err := ep.Listen(ctx, "tcp", 80)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := l.Accept()
		done <- err
	}()
	d.remote.Store(true)
	if _, err := ep.Resolve(ctx, "a"); !errors.Is(err, ErrEgress) {
		t.Fatalf("resolve: %v", err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("accepted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked accept was not released")
	}
}
