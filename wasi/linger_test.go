package wasi

import (
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/go-wasmcontainers/engine/netdriver"
)

// deadlineConn and deadlinePacket take a write deadline, or refuse it.
type deadlineConn struct {
	net.Conn
	err error
}

func (c deadlineConn) SetWriteDeadline(time.Time) error { return c.err }
func (c deadlineConn) Close() error                     { return nil }

type deadlinePacket struct {
	net.PacketConn
	err error
}

func (c deadlinePacket) SetWriteDeadline(time.Time) error { return c.err }

// Who is waited for, and by whom. This test is the first of the file so that
// a wrong answer is reported before another test trips over it.
func TestLingerWaits(t *testing.T) {
	refused := errors.New("no deadline")
	good, bad := deadlineConn{}, deadlineConn{err: refused}
	for _, tc := range []struct {
		name  string
		c     net.Conn
		pc    net.PacketConn
		waits bool // linger itself blocks until the sender is done
		owns  bool // the connection is lingering's to close
	}{
		{"connected datagram", good, deadlinePacket{}, true, false},
		{"connected datagram, conn takes no deadline", bad, deadlinePacket{}, false, false},
		{"datagram takes no deadline", nil, deadlinePacket{err: refused}, false, false},
		{"datagram", nil, deadlinePacket{}, true, false},
		{"stream", good, nil, false, true},
		{"stream takes no deadline", bad, nil, false, false},
	} {
		n, _ := netdriver.NewLocal(netdriver.DefaultPrefix)
		p := netProc(t, n, "linger-wait")
		sent := make(chan struct{})
		got := make(chan bool, 1)
		go func() { got <- p.linger(tc.c, tc.pc, sent) }()
		var owns, waited bool
		select {
		case owns = <-got:
		case <-time.After(50 * time.Millisecond):
			waited = true
		}
		close(sent)
		if waited {
			owns = <-got
		}
		if waited != tc.waits || owns != tc.owns {
			t.Fatalf("%s: waited %v, owns %v; want %v, %v", tc.name, waited, owns, tc.waits, tc.owns)
		}
		p.Close()
	}
}

// pipedStream is a connected socket whose peer takes bytes only when the
// test reads them, so that what a send queued is still queued at close.
func pipedStream(t *testing.T) (*Proc, *sock, net.Conn) {
	t.Helper()
	n, _ := netdriver.NewLocal(netdriver.DefaultPrefix)
	p := netProc(t, n, "linger")
	ours, peer := net.Pipe()
	t.Cleanup(func() { peer.Close() })
	s := &sock{stype: sockStream}
	p.startStream(s, ours)
	return p, s, peer
}

// send queues bytes as sock_send does.
func send(p *Proc, s *sock, b string) {
	p.net.mu.Lock()
	s.wbuf = append(s.wbuf, b...)
	p.net.changed()
	p.net.mu.Unlock()
}

func shortLinger(t *testing.T, d time.Duration) {
	old := lingerTimeout
	lingerTimeout = d
	t.Cleanup(func() { lingerTimeout = old })
}

func TestCloseSendsWhatWasQueued(t *testing.T) {
	p, s, peer := pipedStream(t)
	defer p.Close()
	send(p, s, "answer")
	p.closeSock(s) // returns while the peer has read nothing
	peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, err := io.ReadAll(peer)
	if string(b) != "answer" || err != nil {
		t.Fatalf("peer got %q, %v", b, err)
	}
}

func TestProcCloseWaitsForQueuedBytes(t *testing.T) {
	p, s, peer := pipedStream(t)
	send(p, s, "last words")
	p.closeSock(s)
	done := make(chan struct{})
	go func() { p.Close(); close(done) }()
	select {
	case <-done:
		t.Fatal("Close returned with bytes still queued")
	case <-time.After(50 * time.Millisecond):
	}
	peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if b, err := io.ReadAll(peer); string(b) != "last words" || err != nil {
		t.Fatalf("peer got %q, %v", b, err)
	}
	<-done
}

func TestCloseLingerIsBounded(t *testing.T) {
	shortLinger(t, 100*time.Millisecond)
	p, s, peer := pipedStream(t)
	send(p, s, "never read")
	p.closeSock(s)
	done := make(chan struct{})
	go func() { p.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a peer that does not read holds the process")
	}
	peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if b, err := io.ReadAll(peer); len(b) != 0 || err != nil {
		t.Fatalf("peer got %q, %v: the connection was to be closed", b, err)
	}
}

// slowPacket records the datagrams written to it, each after a delay.
type slowPacket struct {
	net.PacketConn
	mu   sync.Mutex
	sent []string
}

func (c *slowPacket) WriteTo(b []byte, a net.Addr) (int, error) {
	time.Sleep(20 * time.Millisecond)
	c.mu.Lock()
	c.sent = append(c.sent, string(b))
	c.mu.Unlock()
	return c.PacketConn.WriteTo(b, a)
}

func TestCloseSendsQueuedDatagrams(t *testing.T) {
	n, _ := netdriver.NewLocal(netdriver.DefaultPrefix)
	p := netProc(t, n, "linger-udp")
	defer p.Close()
	real, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pc := &slowPacket{PacketConn: real}
	s := &sock{stype: sockDgram}
	p.startPacket(s, pc, nil)
	to := addrPortOf(real.LocalAddr())
	p.net.mu.Lock()
	s.dq = append(s.dq, dgram{to, []byte("one")}, dgram{to, []byte("two")}, dgram{to, []byte("three")})
	p.net.changed()
	p.net.mu.Unlock()
	p.closeSock(s)
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if len(pc.sent) != 3 {
		t.Fatalf("sent %q when close returned", pc.sent)
	}
}
