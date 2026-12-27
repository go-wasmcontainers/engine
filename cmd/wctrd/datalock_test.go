package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-wasmcontainers/engine/api"
	"github.com/go-wasmcontainers/engine/internal/datalock"
	"github.com/go-wasmcontainers/engine/internal/testutil"
)

// tree is the content of every file under root.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		m[strings.TrimPrefix(path, root)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// settled is tree once the running daemon has finished writing: two equal
// readings in a row with no temporary file.
func settled(t *testing.T, root string) map[string]string {
	t.Helper()
	last := tree(t, root)
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		time.Sleep(200 * time.Millisecond)
		next := tree(t, root)
		tmp := false
		for name := range next {
			tmp = tmp || strings.Contains(name, ".tmp-")
		}
		if !tmp && changed(last, next) == nil {
			return next
		}
		last = next
	}
	t.Fatal("the data root did not settle")
	return nil
}

func changed(before, after map[string]string) (names []string) {
	for name, b := range before {
		if a, ok := after[name]; !ok {
			names = append(names, "removed "+name)
		} else if a != b {
			names = append(names, "changed "+name)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			names = append(names, "added "+name)
		}
	}
	return names
}

// A daemon told to stop while it waits for the data root returns that refusal
// and starts nothing. First in the package: were the refusal ignored, later
// tests would crash before any of them could say why.
func TestDaemonStoppedWhileWaitingForDataRoot(t *testing.T) {
	dir := shortDir(t)
	root := filepath.Join(dir, "data")
	release, err := datalock.Acquire(context.Background(), root, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// Should it start all the same, let it return without unlocking anything,
	// so that the assertions below are what fails.
	defer func(d time.Duration, h []func()) { shutdownWait, heldUntilExit = d, h }(shutdownWait, heldUntilExit)
	shutdownWait = 0
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	cmd := rootCmd(nil)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"-H", "unix://" + filepath.Join(dir, "d.sock"), "--data-root", root})
	if err := cmd.ExecuteContext(ctx); !errors.Is(err, datalock.ErrInUse) || !errors.Is(err, context.Canceled) {
		t.Errorf("error %v, want the refusal of the data root", err)
	}
	if strings.Contains(out.String(), "listening") {
		t.Error("it serves a data root another holds:", out.String())
	}
}

// A daemon started while the one before it still holds the data root waits for
// it, then serves.
func TestDaemonWaitsForDataRoot(t *testing.T) {
	dir := shortDir(t)
	root := filepath.Join(dir, "data")
	release, err := datalock.Acquire(context.Background(), root, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan string, 1)
	cmd := rootCmd(ready)
	out := &waitingWriter{said: make(chan struct{}, 1)}
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"-H", "unix://" + filepath.Join(dir, "d.sock"), "--data-root", root})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	select {
	case <-out.said:
	case err := <-done:
		t.Fatal(err)
	}
	if ents, err := os.ReadDir(root); err != nil || len(ents) != 1 {
		t.Fatalf("written before the lock: %v %v", ents, err)
	}
	release()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// A completed shutdown unlocks.
	again, err := datalock.Acquire(context.Background(), root, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	again()
}

// waitingWriter signals the daemon's waiting message.
type waitingWriter struct{ said chan struct{} }

func (w *waitingWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "waiting up to") {
		w.said <- struct{}{}
	}
	return len(p), nil
}

// A request still running when the shutdown gives up may still write, so the
// data root stays locked until the process ends.
func TestUnfinishedShutdownKeepsDataRoot(t *testing.T) {
	defer func(d time.Duration) { shutdownWait = d }(shutdownWait)
	shutdownWait = 200 * time.Millisecond
	dir := shortDir(t)
	root := filepath.Join(dir, "data")
	sock := filepath.Join(dir, "d.sock")
	_, _, stop := startDaemon(t, "-H", "unix://"+sock, "--data-root", root)
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The handler asks for the body, which never comes.
	fmt.Fprint(conn, "POST /containers/create HTTP/1.1\r\nHost: d\r\nContent-Type: application/json\r\nContent-Length: 100\r\nExpect: 100-continue\r\n\r\n")
	if line, err := bufio.NewReader(conn).ReadString('\n'); !strings.Contains(line, "100 Continue") {
		t.Fatal(line, err)
	}
	held := len(heldUntilExit)
	stop()
	if len(heldUntilExit) != held+1 {
		t.Fatal("unlocked with a request still running")
	}
	defer func() {
		heldUntilExit[held]()
		heldUntilExit = heldUntilExit[:held]
	}()
	if _, err := datalock.Acquire(context.Background(), root, 0, func() {}); !errors.Is(err, datalock.ErrInUse) {
		t.Fatal(err)
	}
}

func TestSecondDaemonOnSameDataRoot(t *testing.T) {
	layout := filepath.Join(shortDir(t), "layout")
	testutil.WriteLayout(t, layout, testutil.BuildContent(
		testutil.ImageSpec{RefName: "probe", Module: testutil.Wasm(t, "probe"), ModulePath: "/bin/probe.wasm"},
	))
	dir := shortDir(t)
	root := filepath.Join(dir, "data")
	sock := filepath.Join(dir, "a.sock")
	host, _, stop := startDaemon(t, "-H", "unix://"+sock, "--data-root", root)
	t.Cleanup(stop)

	ctx := context.Background()
	c, err := api.NewClient(host)
	if err != nil {
		t.Fatal(err)
	}
	ref := "oci:" + layout + ":probe"
	if err := c.Pull(ctx, ref, nil); err != nil {
		t.Fatal(err)
	}
	for name, autoRemove := range map[string]bool{"spinning": false, "rm": true} {
		req := api.ContainerCreateRequest{HostConfig: api.HostConfig{AutoRemove: autoRemove}}
		req.Image = ref
		req.Cmd = api.StrSlice{"spin"}
		created, err := c.Create(ctx, name, req)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Start(ctx, created.ID); err != nil {
			t.Fatal(err)
		}
	}
	before := settled(t, root)
	defer func(d time.Duration) { lockWait = d }(lockWait)
	lockWait = 300 * time.Millisecond

	for _, second := range []struct{ name, sock string }{
		{"another socket", filepath.Join(dir, "b.sock")},
		{"the same socket", sock},
	} {
		t.Run(second.name, func(t *testing.T) {
			ready := make(chan string, 1)
			cmd := rootCmd(ready)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs([]string{"-H", "unix://" + second.sock, "--data-root", root})
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- cmd.ExecuteContext(ctx) }()
			select {
			case <-ready:
				t.Error("a second daemon serves the same data root")
				cancel()
				<-done
			case err := <-done:
				want := "another wctrd uses data root " + root
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("error %v, want %q", err, want)
				}
			}
			if d := changed(before, tree(t, root)); d != nil {
				t.Errorf("the running daemon's data root was modified: %v", d)
			}
		})
	}
}
