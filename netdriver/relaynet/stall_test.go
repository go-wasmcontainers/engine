package relaynet_test

import (
	"context"
	"io"
	"net"
	"net/http"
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

// stallable is a TCP connection to the relay which can stop taking writes, as
// a socket does once the far end no longer reads and its buffer is full.
type stallable struct {
	net.Conn
	stalled *atomic.Bool
	once    sync.Once
	closed  chan struct{}
}

func (c *stallable) Write(p []byte) (int, error) {
	if c.stalled.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *stallable) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// TestAKilledContainerDoesNotWaitForAStalledRelayLink kills a guest which
// holds an open stream, and detaches its endpoint, while the engine's link to
// the relay takes no more writes. Both end within seconds: they do not wait
// for the WebSocket's write timeout (30 s).
func TestAKilledContainerDoesNotWaitForAStalledRelayLink(t *testing.T) {
	ctx := context.Background()
	k, err := auth.NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	r, err := relay.New(relay.Config{Keys: k})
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

	var stalled atomic.Bool
	tr := pub.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &stallable{Conn: c, stalled: &stalled, closed: make(chan struct{})}, nil
	}
	alice, err := relaynet.Join(ctx, pub.URL, class.JoinCode, "alice", &http.Client{Transport: tr})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { alice.Close() })
	bob, err := relaynet.Join(ctx, pub.URL, class.JoinCode, "bob", pub.Client())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bob.Close() })

	img := rootfs.New()
	img.MkdirAll("/bin", 0o755)
	img.WriteFile("/bin/netprobe.wasm", testutil.Wasm(t, "netprobe"), 0o755)
	img.Freeze()
	e := wazero.New(wazero.Options{EngineWASI: true, CompilationCache: testutil.CompilationCache()})
	defer e.Close(ctx)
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
	for deadline := time.Now().Add(time.Minute); !strings.Contains(out.String(), "listening"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("web did not listen: %s", out.String())
		}
	}
	curl, err := bob.Driver.Attach(ctx, "curl")
	if err != nil {
		t.Fatal(err)
	}
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := curl.Dial(dctx, "tcp", netip.AddrPortFrom(web.Addr(), 8080))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Half a request: the guest accepts the stream and keeps it open.
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\n"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)

	stalled.Store(true)
	start := time.Now()
	ended := make(chan time.Duration, 1)
	go func() {
		p.Kill()
		p.Wait()
		killed := time.Since(start)
		web.Detach()
		t.Logf("killed after %v, detached after %v", killed.Round(time.Millisecond), time.Since(start).Round(time.Millisecond))
		ended <- time.Since(start)
	}()
	const bound = 10 * time.Second
	select {
	case d := <-ended:
		if d > bound {
			t.Errorf("killed and detached after %v; want within %v", d, bound)
		}
	case <-time.After(bound):
		t.Errorf("not killed and detached within %v", bound)
		t.Logf("ended after %v", (<-ended).Round(time.Millisecond))
	}
}
