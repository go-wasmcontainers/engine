package relaynet_test

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-wasmcontainers/relay/auth"
	v1 "github.com/go-wasmcontainers/relay/gen/relayv1"
	"github.com/go-wasmcontainers/relay/relay"
	"github.com/go-wasmcontainers/relay/server"

	"github.com/go-wasmcontainers/engine/internal/testutil"
	"github.com/go-wasmcontainers/engine/netdriver"
	"github.com/go-wasmcontainers/engine/netdriver/relaynet"
	"github.com/go-wasmcontainers/engine/rootfs"
	"github.com/go-wasmcontainers/engine/runtime"
	"github.com/go-wasmcontainers/engine/runtime/wazero"
)

const (
	shortAttempts = 6
	shortConns    = 400
	shortWorkers  = 8
)

// TestShortConnectionsKeepTheSession guards how a guest socket is closed: a
// close waits for the data queued on it (engine pull request 115). Without
// that wait, answers are lost. It does not tell relay versions apart, since
// with the wait a connection is closed after its sender has finished:
// TestCloseWhileWritingKeepsTheSession covers the relay's side.
//
// A guest's HTTP server answers many short connections over a WebSocket
// relay, closing each as soon as it has written its answer. That must not end
// the engine's relay session on either side, and every connection must be
// answered.
//
// The loss needs an unlucky order, so one attempt often misses it: the test
// makes several, each on a new relay, sessions and guest.
//
// An answer is counted when it starts with a 200 status line.
func TestShortConnectionsKeepTheSession(t *testing.T) {
	e := wazero.New(wazero.Options{EngineWASI: true, CompilationCache: testutil.CompilationCache()})
	defer e.Close(context.Background())
	for attempt := 1; attempt <= shortAttempts && !t.Failed(); attempt++ {
		shortAttempt(t, e, attempt)
	}
}

func shortAttempt(t *testing.T, e *wazero.Executor, attempt int) {
	ctx := context.Background()
	alice, bob := joinPair(t)

	img := rootfs.New()
	img.MkdirAll("/bin", 0o755)
	img.WriteFile("/bin/netprobe.wasm", testutil.Wasm(t, "netprobe"), 0o755)
	img.Freeze()
	web, err := alice.Driver.Attach(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	var out buf
	p, err := e.Start(ctx, runtime.Spec{ID: "web", FS: img.Clone(rootfs.Quota{}), Path: "/bin/netprobe.wasm",
		Args: []string{"netprobe", "serve", "8080"}, Net: netdriver.WithDNS(web), Stdout: &out, Stderr: &out})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { p.Kill(); p.Wait() }()
	for deadline := time.Now().Add(time.Minute); !strings.Contains(out.String(), "listening"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("web did not listen: %s", out.String())
		}
	}
	curl, err := bob.Driver.Attach(ctx, "curl")
	if err != nil {
		t.Fatal(err)
	}

	served, dialing := alice.Driver.Session(), bob.Driver.Session()
	var (
		next, answered atomic.Int32
		wg             sync.WaitGroup
		once           sync.Once
		first          string // the first connection not answered
	)
	start := time.Now()
	failed := func(stage string, err error) {
		once.Do(func() {
			first = fmt.Sprintf("%s failed %v into the attempt: %v", stage, time.Since(start).Round(time.Millisecond), err)
		})
	}
	// Several at once: the session's writer is shared, so a DATA frame can
	// wait for it while its stream is being closed.
	for range shortWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next.Add(1) <= shortConns && served.Err() == nil && dialing.Err() == nil {
				// The relay itself gives a listener 10 s to answer a dial.
				dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				c, err := curl.Dial(dctx, "tcp", netip.AddrPortFrom(web.Addr(), 8080))
				cancel()
				if err != nil {
					failed("dial", err)
					continue
				}
				c.SetDeadline(time.Now().Add(10 * time.Second))
				if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: web\r\nConnection: close\r\n\r\n"); err != nil {
					failed("write", err)
				} else if b, err := io.ReadAll(c); strings.HasPrefix(string(b), "HTTP/1.1 200") {
					answered.Add(1)
				} else {
					failed("read", fmt.Errorf("no 200 status line in %q: %w", b, cmp.Or(err, io.ErrUnexpectedEOF)))
				}
				c.Close()
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start).Round(time.Millisecond)
	settled := time.After(100 * time.Millisecond) // a session's own error may be a moment behind
	for _, side := range []struct {
		name string
		done <-chan struct{}
		err  func() error
	}{{"server", served.Done(), served.Err}, {"client", dialing.Done(), dialing.Err}} {
		select {
		case <-side.done:
		case <-settled:
			settled = time.After(0)
		}
		if err := side.err(); err != nil {
			t.Errorf("attempt %d: after %d answered connections and %v the %s's session ended: %v",
				attempt, answered.Load(), elapsed, side.name, err)
		}
	}
	t.Logf("attempt %d: %d connections, %d answered in %v", attempt, shortConns, answered.Load(), elapsed)
	if n := answered.Load(); n != shortConns {
		t.Errorf("attempt %d: %d of %d connections answered in %v; first failure: %s",
			attempt, n, shortConns, elapsed, cmp.Or(first, "none: a session ended"))
	}
}

// joinPair starts a relay and joins two engines to one class of it. They are
// closed when the test ends.
func joinPair(t *testing.T) (alice, bob *relaynet.Joined) {
	t.Helper()
	ctx := context.Background()
	k, err := auth.NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	// Rates far above the defaults: the tests are about order, not about speed.
	r, err := relay.New(relay.Config{Keys: k, Limits: relay.Limits{
		BytesPerSecond: 1 << 30, BurstBytes: 1 << 30, FramesPerSecond: 1e6, BurstFrames: 1e6}})
	if err != nil {
		t.Fatal(err)
	}
	class, err := r.CreateClass(relay.ClassSpec{Name: "net101", Template: v1.Template_TEMPLATE_NEUTRON_DEFAULT})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := auth.RandomToken()
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.New(server.Config{Relay: r, AdminToken: admin})
	if err != nil {
		t.Fatal(err)
	}
	pub := httptest.NewTLSServer(s.Public())
	t.Cleanup(pub.Close)
	alice, err = relaynet.Join(ctx, pub.URL, class.JoinCode, "alice", pub.Client())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { alice.Close() })
	bob, err = relaynet.Join(ctx, pub.URL, class.JoinCode, "bob", pub.Client())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bob.Close() })
	return alice, bob
}
