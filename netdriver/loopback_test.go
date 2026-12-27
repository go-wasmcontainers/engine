package netdriver

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"testing"
	"time"
)

// relayLike is a network run by somebody else, as the relay's driver is:
// no prefix, and every address it is given leaves the engine. It records
// each one.
type relayLike struct {
	Endpoint
	mu   sync.Mutex
	sent []string
}

func (r *relayLike) Remote() bool { return true }

func (r *relayLike) note(s string) {
	r.mu.Lock()
	r.sent = append(r.sent, s)
	r.mu.Unlock()
}

func (r *relayLike) Dial(ctx context.Context, network string, a netip.AddrPort) (net.Conn, error) {
	r.note(network + " " + a.String())
	return nil, syscall.EHOSTUNREACH
}

func (r *relayLike) Resolve(_ context.Context, name string) ([]netip.Addr, error) {
	r.note("resolve " + name)
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

func (r *relayLike) ListenPacket(ctx context.Context, network string, port uint16) (net.PacketConn, error) {
	pc, err := r.Endpoint.ListenPacket(ctx, network, port)
	if err != nil {
		return nil, err
	}
	return &relayPacket{pc, r}, nil
}

type relayPacket struct {
	net.PacketConn
	r *relayLike
}

func (p *relayPacket) WriteTo(b []byte, a net.Addr) (int, error) {
	p.r.note("datagram " + a.String())
	return len(b), nil
}

func (r *relayLike) check(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sent) != 0 {
		t.Errorf("sent to the remote network: %q", r.sent)
	}
}

// onNetworks is a container on the named networks, in order: "class" is
// remote, "bridge" a local one.
func onNetworks(t *testing.T, names ...string) (*Multi, *relayLike, *Local) {
	t.Helper()
	bridge, err := NewLocal(netip.MustParsePrefix("10.89.0.0/24"))
	if err != nil {
		t.Fatal(err)
	}
	class, err := NewLocal(netip.MustParsePrefix("10.77.0.0/24"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bridge.Close(); class.Close() })
	m := NewMulti()
	t.Cleanup(func() { m.Detach() })
	var relay *relayLike
	for _, n := range names {
		var ep Endpoint
		if n == "class" {
			e, err := class.Attach(ctx, "app")
			if err != nil {
				t.Fatal(err)
			}
			relay = &relayLike{Endpoint: e}
			ep = relay
		} else if ep, err = bridge.Attach(ctx, "app"); err != nil {
			t.Fatal(err)
		}
		if err := m.Add(ctx, n, ep); err != nil {
			t.Fatal(err)
		}
	}
	return m, relay, bridge
}

var loopbacks = []string{"127.0.0.1", "127.45.6.7", "::1", "::ffff:127.0.0.1", "0.0.0.0"}

// tcpLoopback dials each loopback address and returns the address the
// accepted connection came from.
func tcpLoopback(t *testing.T, m *Multi, l net.Listener) netip.Addr {
	t.Helper()
	var from netip.Addr
	for _, a := range loopbacks {
		c, err := m.Dial(ctx, "tcp", netip.AddrPortFrom(netip.MustParseAddr(a), portOf(l.Addr())))
		if err != nil {
			t.Fatalf("dial %s: %v", a, err)
		}
		s, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		from = s.RemoteAddr().(*net.TCPAddr).AddrPort().Addr()
		go func() { c.Write([]byte("hi")); c.(interface{ CloseWrite() error }).CloseWrite() }()
		if b, err := io.ReadAll(s); err != nil || string(b) != "hi" {
			t.Fatalf("%s: read %q, %v", a, b, err)
		}
		c.Close()
		s.Close()
	}
	return from
}

func TestLoopbackStaysInTheContainer(t *testing.T) {
	for _, order := range [][]string{{"class"}, {"class", "bridge"}, {"bridge", "class"}, {"bridge"}} {
		m, relay, _ := onNetworks(t, order...)
		l, err := m.Listen(ctx, "tcp", 8000)
		if err != nil {
			t.Fatal(err)
		}
		from := tcpLoopback(t, m, l)
		// Never a loopback source: a server that trusts its own localhost
		// must not trust what a published port carries in.
		if from.IsLoopback() {
			t.Errorf("%v: accepted from %s", order, from)
		}
		// With a bridge, the source is the bridge address, as before.
		if len(order) > 1 || order[0] == "bridge" {
			if !netip.MustParsePrefix("10.89.0.0/24").Contains(from) {
				t.Errorf("%v: accepted from %s, not the bridge", order, from)
			}
		}
		if _, err := m.Dial(ctx, "tcp", netip.MustParseAddrPort("127.0.0.1:8001")); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Errorf("%v: nothing listens: %v", order, err)
		}
		if got, err := m.Resolve(ctx, "LocalHost."); err != nil || len(got) != 1 || got[0] != netip.MustParseAddr("127.0.0.1") {
			t.Errorf("%v: localhost = %v, %v", order, got, err)
		}
		if relay != nil {
			relay.check(t)
		}
	}
}

func TestLoopbackAcrossDisconnect(t *testing.T) {
	m, relay, bridge := onNetworks(t, "bridge", "class")
	l, err := m.Listen(ctx, "tcp", 8000)
	if err != nil {
		t.Fatal(err)
	}
	ep, _ := m.Remove("bridge")
	ep.Detach()
	tcpLoopback(t, m, l)
	ep, err = bridge.Attach(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Add(ctx, "bridge", ep); err != nil {
		t.Fatal(err)
	}
	tcpLoopback(t, m, l)
	relay.check(t)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Dial(ctx, "tcp", netip.MustParseAddrPort("127.0.0.1:8000")); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("closed listener: %v", err)
	}
}

// Another container's listener is not behind this one's loopback.
func TestLoopbackIsNotAnotherContainer(t *testing.T) {
	m, relay, bridge := onNetworks(t, "class")
	other, err := bridge.Attach(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Listen(ctx, "tcp", 8000); err != nil {
		t.Fatal(err)
	}
	n := NewMulti()
	defer n.Detach()
	if err := n.Add(ctx, "bridge", other); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Dial(ctx, "tcp", netip.MustParseAddrPort("127.0.0.1:8000")); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("reached another container: %v", err)
	}
	relay.check(t)
}

func recv(t *testing.T, p net.PacketConn, want string) net.Addr {
	t.Helper()
	b := make([]byte, 64)
	p.SetReadDeadline(time.Now().Add(5 * time.Second))
	k, from, err := p.ReadFrom(b)
	if err != nil || string(b[:k]) != want {
		t.Fatalf("read %q, %v; want %q", b[:k], err, want)
	}
	return from
}

func TestLoopbackDatagrams(t *testing.T) {
	for _, order := range [][]string{{"class"}, {"class", "bridge"}, {"bridge", "class"}} {
		m, relay, _ := onNetworks(t, order...)
		srv, err := m.ListenPacket(ctx, "udp", 5000)
		if err != nil {
			t.Fatal(err)
		}
		// A connected socket, as the published port's forwarder opens.
		for _, a := range []string{"127.0.0.1", "::1", "127.9.9.9"} {
			c, err := m.Dial(ctx, "udp", netip.AddrPortFrom(netip.MustParseAddr(a), 5000))
			if err != nil {
				t.Fatalf("%v: dial %s: %v", order, a, err)
			}
			c.Write([]byte("ping"))
			from := recv(t, srv, "ping")
			if _, err := srv.WriteTo([]byte("pong"), from); err != nil {
				t.Fatal(err)
			}
			b := make([]byte, 64)
			c.SetReadDeadline(time.Now().Add(5 * time.Second))
			if k, err := c.Read(b); err != nil || string(b[:k]) != "pong" {
				t.Fatalf("%v: %s: reply %q, %v", order, a, b[:k], err)
			}
			c.Close()
		}
		// One bound socket to another, by 127.0.0.1.
		cli, err := m.ListenPacket(ctx, "udp", 5001)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cli.WriteTo([]byte("a"), net.UDPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:5000"))); err != nil {
			t.Fatal(err)
		}
		from := recv(t, srv, "a")
		if _, err := srv.WriteTo([]byte("b"), from); err != nil {
			t.Fatal(err)
		}
		recv(t, cli, "b")
		if relay != nil {
			relay.check(t)
		}
		cli.Close()
		srv.Close()
	}
}
