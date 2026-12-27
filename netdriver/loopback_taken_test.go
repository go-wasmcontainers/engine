package netdriver

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"syscall"
	"testing"
)

// A port already held on the container's private loopback is reported, not
// left out of the listener in silence.
func TestLoopbackPortTaken(t *testing.T) {
	m, _, _ := onNetworks(t, "class")
	if _, err := m.lo.Listen(ctx, "tcp", 9000); err != nil {
		t.Fatal(err)
	}
	if _, err := m.lo.ListenPacket(ctx, "udp", 9000); err != nil {
		t.Fatal(err)
	}
	// errLoopbackTaken: refused at the first pass, not by the network's own
	// port on a second one.
	if _, err := m.Listen(ctx, "tcp", 9000); !errors.Is(err, errLoopbackTaken) || !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("tcp: %v", err)
	}
	if _, err := m.ListenPacket(ctx, "udp", 9000); !errors.Is(err, errLoopbackTaken) {
		t.Errorf("udp: %v", err)
	}
	// Refused whole: the network's side of the port is free again.
	for _, e := range m.Endpoints() {
		l, err := e.Endpoint.Listen(ctx, "tcp", 9000)
		if err != nil {
			t.Fatalf("%s: %v", e.Endpoint.Addr(), err)
		}
		l.Close()
	}
}

// A picked port is one that is free on the loopback too.
func TestPickedPortIsFreeOnTheLoopback(t *testing.T) {
	m, _, _ := onNetworks(t, "class")
	for range 8 {
		if _, err := m.lo.Listen(ctx, "tcp", 0); err != nil {
			t.Fatal(err)
		}
		if _, err := m.lo.ListenPacket(ctx, "udp", 0); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 {
		l, err := m.Listen(ctx, "tcp", 0)
		if err != nil {
			t.Fatal(err)
		}
		c, err := m.Dial(ctx, "tcp", netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), portOf(l.Addr())))
		if err != nil {
			t.Fatalf("port %d: %v", portOf(l.Addr()), err)
		}
		s, err := l.Accept() // from l, not from whoever else holds the port
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		c.Close()
		p, err := m.ListenPacket(ctx, "udp", 0)
		if err != nil {
			t.Fatal(err)
		}
		lo, _ := m.lo.ListenPacket(ctx, "udp", portOf(p.LocalAddr()))
		if lo != nil {
			t.Fatalf("udp port %d was left out of the loopback", portOf(p.LocalAddr()))
		}
	}
}

// A network the user made over the private range keeps it.
func TestNetworkOverTheLoopbackRange(t *testing.T) {
	n, err := NewLocal(netip.MustParsePrefix("169.254.127.0/24"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	app, err := n.Attach(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := n.Attach(ctx, "peer")
	if err != nil {
		t.Fatal(err)
	}
	if !loopPrefix.Contains(peer.Addr()) {
		t.Fatalf("peer %s is outside %s: the test proves nothing", peer.Addr(), loopPrefix)
	}
	l, err := peer.Listen(ctx, "tcp", 80)
	if err != nil {
		t.Fatal(err)
	}
	m := NewMulti()
	t.Cleanup(func() { m.Detach() })
	if err := m.Add(ctx, "n", app); err != nil {
		t.Fatal(err)
	}
	c, err := m.Dial(ctx, "tcp", netip.AddrPortFrom(peer.Addr(), 80))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	l.Close()
}

// noListen fails to listen. The closed socket it returns with the error lets a
// caller that ignores the error go on, so the test sees what it answered.
type noListen struct{ Endpoint }

var errNoListen = errors.New("cannot listen")

func (n noListen) Listen(ctx context.Context, network string, port uint16) (net.Listener, error) {
	l, err := n.Endpoint.Listen(ctx, network, 0)
	if err != nil {
		return nil, err
	}
	l.Close()
	return l, errNoListen
}

func (n noListen) ListenPacket(ctx context.Context, network string, port uint16) (net.PacketConn, error) {
	p, err := n.Endpoint.ListenPacket(ctx, network, 0)
	if err != nil {
		return nil, err
	}
	p.Close()
	return p, errNoListen
}

// A network that cannot listen fails the whole call, and the ports already
// opened on the other networks are freed.
func TestListenFailsWhole(t *testing.T) {
	m, relay, _ := onNetworks(t, "class")
	n, err := NewLocal(netip.MustParsePrefix("10.66.0.0/24"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	bad, err := n.Attach(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Add(ctx, "bad", noListen{bad}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Listen(ctx, "tcp", 9000); !errors.Is(err, errNoListen) {
		t.Errorf("tcp: %v", err)
	}
	if _, err := m.ListenPacket(ctx, "udp", 9000); !errors.Is(err, errNoListen) {
		t.Errorf("udp: %v", err)
	}
	l, err := relay.Endpoint.Listen(ctx, "tcp", 9000)
	if err != nil {
		t.Fatalf("tcp port still held: %v", err)
	}
	l.Close()
	p, err := relay.Endpoint.ListenPacket(ctx, "udp", 9000)
	if err != nil {
		t.Fatalf("udp port still held: %v", err)
	}
	p.Close()
}

// A container on no network listens nowhere, its loopback included.
func TestListenWithNoNetwork(t *testing.T) {
	m := NewMulti()
	t.Cleanup(func() { m.Detach() })
	if _, err := m.Listen(ctx, "tcp", 9000); !errors.Is(err, syscall.ENETDOWN) {
		t.Errorf("tcp: %v", err)
	}
	if _, err := m.ListenPacket(ctx, "udp", 9000); !errors.Is(err, syscall.ENETDOWN) {
		t.Errorf("udp: %v", err)
	}
}
