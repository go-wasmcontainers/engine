package wasi

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/go-wasmcontainers/engine/netdriver"
)

func drainTimeout(t *testing.T, d time.Duration) {
	old := DrainTimeout
	DrainTimeout = d
	t.Cleanup(func() { DrainTimeout = old })
}

// stuckStreams closes n sockets of p whose peers never read, and returns the
// peers.
func stuckStreams(t *testing.T, p *Proc, n int) []net.Conn {
	t.Helper()
	peers := make([]net.Conn, n)
	for i := range peers {
		ours, peer := net.Pipe()
		t.Cleanup(func() { peer.Close() })
		peers[i] = peer
		s := &sock{stype: sockStream}
		p.startStream(s, ours)
		send(p, s, "never read")
		p.closeSock(s)
	}
	return peers
}

// closes returns when p.Close has, failing after limit.
func closes(t *testing.T, done <-chan struct{}, limit time.Duration) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("Close not back after %v", limit)
	}
}

func closing(p *Proc) <-chan struct{} {
	done := make(chan struct{})
	go func() { p.Close(); close(done) }()
	return done
}

func TestProcCloseHasOneShortDeadline(t *testing.T) {
	drainTimeout(t, 200*time.Millisecond)
	p, _, _ := pipedStream(t)
	stuckStreams(t, p, 8)
	closes(t, closing(p), 3*time.Second)
}

func TestAbortEndsAWaitStarted(t *testing.T) {
	drainTimeout(t, time.Hour)
	p, _, _ := pipedStream(t)
	stuckStreams(t, p, 1)
	done := closing(p)
	select {
	case <-done:
		t.Fatal("Close did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	p.Abort()
	p.Abort() // twice is once
	closes(t, done, 3*time.Second)
}

// stuckPacket is a datagram socket whose writes return only when the test
// releases them, and which honours no deadline.
type stuckPacket struct {
	net.PacketConn
	release <-chan struct{}
}

func (stuckPacket) SetWriteDeadline(time.Time) error { return nil }
func (stuckPacket) Close() error                     { return nil }
func (stuckPacket) LocalAddr() net.Addr              { return &net.UDPAddr{Port: 1} }
func (c stuckPacket) ReadFrom([]byte) (int, net.Addr, error) {
	<-c.release
	return 0, nil, net.ErrClosed
}
func (c stuckPacket) WriteTo([]byte, net.Addr) (int, error) {
	<-c.release
	return 0, net.ErrClosed
}

// Five datagram sockets that never send share one deadline, and it holds
// though they ignore theirs.
func TestStuckDatagramsShareTheDeadline(t *testing.T) {
	drainTimeout(t, 400*time.Millisecond)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	p, _, _ := pipedStream(t)
	for range 5 {
		s := &sock{stype: sockDgram}
		p.startPacket(s, stuckPacket{release: release}, nil)
		p.net.mu.Lock()
		s.dq = append(s.dq, dgram{b: []byte("stuck")})
		p.net.changed()
		p.alloc(&fdEntry{sock: s})
		p.net.mu.Unlock()
	}
	closes(t, closing(p), 1500*time.Millisecond)
}

// A datagram already being written is waited for like a queued one.
func TestCloseWaitsForTheDatagramBeingSent(t *testing.T) {
	n, _ := netdriver.NewLocal(netdriver.DefaultPrefix)
	p := netProc(t, n, "linger-udp-inflight")
	defer p.Close()
	real, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pc := &slowPacket{PacketConn: real}
	s := &sock{stype: sockDgram}
	p.startPacket(s, pc, nil)
	p.net.mu.Lock()
	s.dq = append(s.dq, dgram{addrPortOf(real.LocalAddr()), []byte("only")})
	p.net.changed()
	p.net.mu.Unlock()
	for taken := false; !taken; {
		p.net.mu.Lock()
		taken = len(s.dq) == 0
		p.net.mu.Unlock()
	}
	p.closeSock(s)
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if len(pc.sent) != 1 {
		t.Fatalf("sent %q when close returned", pc.sent)
	}
}

// One container keeps at most maxLingering closed sockets sending.
func TestLingeringIsCapped(t *testing.T) {
	drainTimeout(t, 50*time.Millisecond)
	p, _, _ := pipedStream(t)
	defer p.Close()
	peers := stuckStreams(t, p, maxLingering+1)
	over := peers[maxLingering]
	over.SetReadDeadline(time.Now().Add(3 * time.Second))
	if b, err := io.ReadAll(over); len(b) != 0 || err != nil {
		t.Fatalf("socket over the cap: %q, %v; want closed at once", b, err)
	}
	kept := peers[0]
	kept.SetReadDeadline(time.Now().Add(3 * time.Second))
	b := make([]byte, 10)
	if _, err := io.ReadFull(kept, b); err != nil || string(b) != "never read" {
		t.Fatalf("socket under the cap: %q, %v", b, err)
	}
}
