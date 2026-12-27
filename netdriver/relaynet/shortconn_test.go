package relaynet_test

import (
	"context"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-wasmcontainers/relay/auth"
	v1 "github.com/go-wasmcontainers/relay/gen/relayv1"
	"github.com/go-wasmcontainers/relay/relay"

	"github.com/go-wasmcontainers/engine/internal/testutil"
	"github.com/go-wasmcontainers/engine/netdriver"
	"github.com/go-wasmcontainers/engine/netdriver/relaynet"
	"github.com/go-wasmcontainers/engine/rootfs"
	"github.com/go-wasmcontainers/engine/runtime"
	"github.com/go-wasmcontainers/engine/runtime/wazero"
)

// TestShortConnectionsKeepTheSession: a guest's HTTP server answers hundreds
// of short connections, closing each as soon as it has written its answer,
// while the answer may still be going out. That must not end the engine's
// relay session (github.com/go-wasmcontainers/relay/issues/45).
//
// Only the session is judged: an answer cut short by the close is not.
func TestShortConnectionsKeepTheSession(t *testing.T) {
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
	alice := relaynet.New(session(t, r, class.JoinCode, "alice"))
	bob := relaynet.New(session(t, r, class.JoinCode, "bob"))
	defer alice.Close()
	defer bob.Close()

	img := rootfs.New()
	img.MkdirAll("/bin", 0o755)
	img.WriteFile("/bin/netprobe.wasm", testutil.Wasm(t, "netprobe"), 0o755)
	img.Freeze()
	e := wazero.New(wazero.Options{EngineWASI: true, CompilationCache: testutil.CompilationCache()})
	defer e.Close(context.Background())
	ctx := context.Background()
	web, err := alice.Attach(ctx, "web")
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
	for deadline := time.Now().Add(time.Minute); !strings.Contains(out.String(), "listening"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("web did not listen: %s", out.String())
		}
	}

	curl, err := bob.Attach(ctx, "curl")
	if err != nil {
		t.Fatal(err)
	}
	const conns, workers = 2000, 24
	var answered atomic.Int32
	// The answer echoes the path: a long one takes more than one DATA frame,
	// so the close falls more often inside the write.
	req := "GET /" + strings.Repeat("x", 100<<10) + " HTTP/1.1\r\nHost: web\r\nConnection: close\r\n\r\n"
	// Several at once: the session's writer is shared, so a DATA frame can
	// wait for it while its stream is being closed.
	var (
		next atomic.Int32
		wg   sync.WaitGroup
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := next.Add(1); i <= conns && alice.Session().Err() == nil; i = next.Add(1) {
				dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				c, err := curl.Dial(dctx, "tcp", netip.AddrPortFrom(web.Addr(), 8080))
				cancel()
				if err != nil {
					select { // the session's own error may be a moment behind
					case <-alice.Session().Done():
					case <-time.After(2 * time.Second):
					}
					t.Errorf("connection %d (%d answered): %v; server session: %v", i, answered.Load(), err, alice.Session().Err())
					return
				}
				exchange(c, req, &answered)
			}
		}()
	}
	wg.Wait()
	if err := alice.Session().Err(); err != nil {
		t.Fatalf("after %d answered connections the server's session ended: %v", answered.Load(), err)
	}
	t.Logf("%d connections, %d answered", conns, answered.Load())
	if answered.Load() == 0 {
		t.Fatal("no connection was answered: the server did nothing")
	}
}

// exchange sends one request and reads until the server closes.
func exchange(c net.Conn, req string, answered *atomic.Int32) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, req); err != nil {
		return
	}
	b, _ := io.ReadAll(c)
	if strings.HasPrefix(string(b), "HTTP/1.1 200") {
		answered.Add(1)
	}
}
