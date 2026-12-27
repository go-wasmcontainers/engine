package relaynet_test

import (
	"context"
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
	shortAttempts = 20
	shortConns    = 400
	shortWorkers  = 8
	// One in ten: far over a server that loses almost everything. A correct
	// build answered 391 to 400 on a Linux machine, and as few as 173 on the
	// macOS CI runner.
	shortFloor = shortConns / 10
)

// TestShortConnectionsKeepTheSession: a guest's HTTP server answers many short
// connections over a WebSocket relay, closing each as soon as it has written
// its answer, while the answer may still be going out. That must not end the
// engine's relay session (github.com/go-wasmcontainers/relay, pull request 45).
//
// The defect needs an unlucky order, so one attempt often misses it: the test
// makes several, each on a new relay, sessions and guest.
//
// An answer is counted when it starts with a 200 status line. Whole answers are
// not required, nor all of them: the engine still closes a socket without
// sending what is queued (github.com/go-wasmcontainers/engine, pull request
// 115), so some answers are cut short or lost with the session up.
func TestShortConnectionsKeepTheSession(t *testing.T) {
	e := wazero.New(wazero.Options{EngineWASI: true, CompilationCache: testutil.CompilationCache()})
	defer e.Close(context.Background())
	for attempt := 1; attempt <= shortAttempts && !t.Failed(); attempt++ {
		shortAttempt(t, e, attempt)
	}
}

func shortAttempt(t *testing.T, e *wazero.Executor, attempt int) {
	ctx := context.Background()
	k, err := auth.NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	// Rates far above the defaults: the test is about order, not about speed.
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
	defer pub.Close()
	alice, err := relaynet.Join(ctx, pub.URL, class.JoinCode, "alice", pub.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	bob, err := relaynet.Join(ctx, pub.URL, class.JoinCode, "bob", pub.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()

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

	served := alice.Driver.Session()
	var (
		next, answered, undialed atomic.Int32
		wg                       sync.WaitGroup
	)
	// Several at once: the session's writer is shared, so a DATA frame can
	// wait for it while its stream is being closed.
	for range shortWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next.Add(1) <= shortConns && served.Err() == nil {
				// The relay itself gives a listener 10 s to answer a dial.
				dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				c, err := curl.Dial(dctx, "tcp", netip.AddrPortFrom(web.Addr(), 8080))
				cancel()
				if err != nil {
					undialed.Add(1) // not answered either
					continue
				}
				c.SetDeadline(time.Now().Add(10 * time.Second))
				if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: web\r\nConnection: close\r\n\r\n"); err == nil {
					b, _ := io.ReadAll(c)
					if strings.HasPrefix(string(b), "HTTP/1.1 200") {
						answered.Add(1)
					}
				}
				c.Close()
			}
		}()
	}
	wg.Wait()
	select { // the session's own error may be a moment behind
	case <-served.Done():
	case <-time.After(100 * time.Millisecond):
	}
	if err := served.Err(); err != nil {
		t.Fatalf("attempt %d: after %d answered connections the server's session ended: %v", attempt, answered.Load(), err)
	}
	t.Logf("attempt %d: %d connections, %d answered, %d not dialed", attempt, shortConns, answered.Load(), undialed.Load())
	if n := answered.Load(); n < shortFloor {
		t.Fatalf("attempt %d: %d of %d connections answered, want at least %d", attempt, n, shortConns, shortFloor)
	}
}
