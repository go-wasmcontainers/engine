package relaynet_test

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"
)

const (
	raceConns   = 400
	raceWorkers = 16
	raceChunk   = 512
)

// TestCloseWhileWritingKeepsTheSession closes a connection of the relay driver
// while another goroutine is writing on it, with no guest and no guest socket
// in between. That must not end the relay session on either side, and the peer
// must read every byte Write accepted, then the end of the stream
// (github.com/go-wasmcontainers/relay, pull request 45).
//
// The defect needs an unlucky order, so the test closes many connections while
// the session's writer is shared. It met the defect in every run on two or
// more cores; on one, a pass proves less. On an overloaded machine the
// one-minute context can run out before the connections are done.
func TestCloseWhileWritingKeepsTheSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	alice, bob := joinPair(t)
	web, err := alice.Driver.Attach(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	curl, err := bob.Driver.Attach(ctx, "curl")
	if err != nil {
		t.Fatal(err)
	}
	l, err := web.Listen(ctx, "tcp", 8080)
	if err != nil {
		t.Fatal(err)
	}

	var accepted [raceConns]chan int // the bytes Write accepted
	for i := range accepted {
		accepted[i] = make(chan int, 1)
	}
	var serving sync.WaitGroup
	defer serving.Wait()
	defer l.Close()
	serving.Add(1)
	go func() {
		defer serving.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			serving.Add(1)
			go func() {
				defer serving.Done()
				writeAndClose(c, accepted[:])
			}()
		}
	}()

	served, dialing := alice.Driver.Session(), bob.Driver.Session()
	var wg sync.WaitGroup
	for w := range raceWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := w; i < raceConns && !t.Failed() && served.Err() == nil && dialing.Err() == nil; i += raceWorkers {
				c, err := curl.Dial(ctx, "tcp", netip.AddrPortFrom(web.Addr(), 8080))
				if err != nil {
					t.Errorf("connection %d: dial: %v", i, err)
					return
				}
				c.SetDeadline(time.Now().Add(10 * time.Second))
				if _, err := c.Write(binary.BigEndian.AppendUint32(nil, uint32(i))); err != nil {
					t.Errorf("connection %d: write: %v", i, err)
				}
				read, err := io.Copy(io.Discard, c)
				c.Close()
				if err != nil {
					t.Errorf("connection %d: after %d bytes: %v", i, read, err)
					return
				}
				select {
				case n := <-accepted[i]:
					if int64(n) != read {
						t.Errorf("connection %d: read %d bytes of the %d written", i, read, n)
					}
				case <-ctx.Done():
					t.Errorf("connection %d: the writer did not finish", i)
					return
				}
			}
		}()
	}
	wg.Wait()
	time.Sleep(100 * time.Millisecond) // a session's own error may be a moment behind
	if err := served.Err(); err != nil {
		t.Errorf("the server's session ended: %v", err)
	}
	if err := dialing.Err(); err != nil {
		t.Errorf("the client's session ended: %v", err)
	}
}

// writeAndClose reads the connection's number, then writes on c in one
// goroutine and closes it from another, and reports how much Write accepted.
func writeAndClose(c net.Conn, accepted []chan int) {
	var id [4]byte
	if _, err := io.ReadFull(c, id[:]); err != nil {
		c.Close()
		return
	}
	i := binary.BigEndian.Uint32(id[:])
	// done is buffered: the writer must end, and release started, even if it
	// stops before its turn to start the close.
	started, done := make(chan struct{}), make(chan int, 1)
	start := sync.OnceFunc(func() { close(started) })
	go func() {
		defer start() // if Write fails before its turn came
		chunk := make([]byte, raceChunk)
		total := 0
		// Less than the stream's window in all: Write never waits for the
		// peer, so Close meets it between two chunks or inside one.
		for k := range 100 {
			n, err := c.Write(chunk)
			total += n
			if k == int(i%16) {
				start()
			}
			if err != nil {
				break
			}
		}
		done <- total
	}()
	<-started
	c.Close()
	accepted[i] <- <-done
}
