package wazero

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/go-wasmcontainers/engine/internal/testutil"
	"github.com/go-wasmcontainers/engine/netdriver"
	"github.com/go-wasmcontainers/engine/rootfs"
	"github.com/go-wasmcontainers/engine/runtime"
	"github.com/go-wasmcontainers/engine/wasi"
)

// A server holding answers for a peer that never reads them ends at once when
// it is killed or runs out of time, however long it would be let drain.
func TestForcedEndDoesNotWaitForThePeer(t *testing.T) {
	img := lower(t, "netprobe")
	e := New(Options{EngineWASI: true, CompilationCache: testutil.CompilationCache()})
	defer e.Close(context.Background())
	old := wasi.DrainTimeout
	wasi.DrainTimeout = time.Hour
	t.Cleanup(func() { wasi.DrainTimeout = old })
	ctx := context.Background()
	for _, timeout := range []time.Duration{0, 8 * time.Second} {
		n, err := netdriver.NewLocal(netdriver.DefaultPrefix)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { n.Close() })
		ep, err := n.Attach(ctx, "web")
		if err != nil {
			t.Fatal(err)
		}
		var out syncBuf
		p, err := e.Start(ctx, runtime.Spec{ID: "web", FS: img.Clone(rootfs.Quota{}), Path: "/bin/netprobe.wasm",
			Args: []string{"netprobe", "serve", "8080"}, Net: netdriver.WithDNS(ep), Stdout: &out, Stderr: &out, Timeout: timeout})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.Kill() })
		started := time.Now()
		waitFor(t, &out, "listening on")
		cl, err := n.Attach(ctx, "peer")
		if err != nil {
			t.Fatal(err)
		}
		c, err := cl.Dial(ctx, "tcp", netip.AddrPortFrom(ep.Addr(), 8080))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		go func() {
			for {
				if _, err := c.Write([]byte("GET /class HTTP/1.1\r\nHost: web\r\n\r\n")); err != nil {
					return
				}
			}
		}()
		time.Sleep(2 * time.Second) // the buffers fill
		end := started.Add(timeout)
		if timeout == 0 {
			end = time.Now()
			p.Kill()
		}
		done := make(chan runtime.Result, 1)
		go func() { done <- p.Wait() }()
		select {
		case res := <-done:
			if !res.DrainUntil.IsZero() {
				t.Errorf("timeout %v: a forced end is given until %v to drain", timeout, res.DrainUntil)
			}
		case <-time.After(time.Until(end) + 5*time.Second):
			t.Fatalf("timeout %v: still waiting 5s after the end was forced", timeout)
		}
	}
}

// A guest that ends by itself leaves a deadline for what is left to send.
func TestNaturalEndGivesADrainDeadline(t *testing.T) {
	e := New(Options{EngineWASI: true, CompilationCache: testutil.CompilationCache()})
	defer e.Close(context.Background())
	p, err := e.Start(context.Background(), runtime.Spec{ID: "x", FS: lower(t, "netprobe"), Path: "/bin/netprobe.wasm", Args: []string{"netprobe"}})
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	res := p.Wait()
	if res.DrainUntil.Before(before) || res.DrainUntil.After(time.Now().Add(wasi.DrainTimeout)) {
		t.Fatalf("drain until %v, ended around %v", res.DrainUntil, before)
	}
}
