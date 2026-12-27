package portmap

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/go-wasmcontainers/engine/netdriver"
)

// drainSize is more than the sockets between a proxy and a client that does
// not read can hold.
const drainSize = 32 << 20

// sender publishes a port whose container side answers each client with
// drainSize bytes and closes, and returns a client that has read none.
func sender(t *testing.T) (*Set, net.Conn) {
	t.Helper()
	n, err := netdriver.NewLocal(netdriver.DefaultPrefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	ep, err := n.Attach(context.Background(), "web")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := ep.Listen(context.Background(), "tcp", 80)
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		close(accepted)
		c.Write(bytes.Repeat([]byte("a"), drainSize))
		c.Close()
	}()
	m, _ := ParseSpecs([]string{"127.0.0.1::80"})
	s, err := Publish(context.Background(), OS{}, ep.Dial, m, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	c, err := net.Dial("tcp", tcpAddr(t, s, Key{80, "tcp"}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the client did not reach the container")
	}
	return s, c
}

func drained(s *Set, until time.Time, forced <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() { s.Drain(until, forced); close(done) }()
	return done
}

func back(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Drain not back")
	}
}

func TestDrainSendsTheWholeReply(t *testing.T) {
	s, c := sender(t)
	done := drained(s, time.Now().Add(time.Minute), nil)
	time.Sleep(100 * time.Millisecond)
	c.SetReadDeadline(time.Now().Add(30 * time.Second))
	n, err := io.Copy(io.Discard, c)
	if n != drainSize || err != nil {
		t.Fatalf("got %d of %d bytes, %v", n, drainSize, err)
	}
	back(t, done)
}

func TestDrainStopsAtItsDeadline(t *testing.T) {
	s, _ := sender(t)
	start := time.Now()
	back(t, drained(s, start.Add(300*time.Millisecond), nil))
	if d := time.Since(start); d < 300*time.Millisecond {
		t.Fatalf("back after %v", d)
	}
}

func TestDrainIsForced(t *testing.T) {
	s, _ := sender(t)
	forced := make(chan struct{})
	done := drained(s, time.Now().Add(time.Hour), forced)
	time.Sleep(100 * time.Millisecond)
	close(forced)
	back(t, done)
}

// A client accepted just before the listener closed is refused: a proxy that
// drains, one that is closed and a full one all take no more.
func TestTrackRefuses(t *testing.T) {
	for name, p := range map[string]*tcpProxy{
		"draining": {draining: true, lim: Limits{MaxConns: 1}},
		"closed":   {closed: true, lim: Limits{MaxConns: 1}},
		"full":     {},
	} {
		p.conns = map[net.Conn]struct{}{}
		c, other := net.Pipe()
		if p.track(c) || len(p.conns) != 0 {
			t.Errorf("%s: client taken", name)
		}
		c.Close()
		other.Close()
	}
}
