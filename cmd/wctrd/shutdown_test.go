package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	engine "github.com/go-wasmcontainers/engine/runtime"
	"github.com/go-wasmcontainers/engine/runtime/wazero"
)

// stuckExecutor fails to close, as one still compiling at its deadline does.
type stuckExecutor struct {
	engine.Executor
	left time.Duration // until the deadline of Close's context; 0 without one
}

func (e *stuckExecutor) Close(ctx context.Context) error {
	if d, ok := ctx.Deadline(); ok {
		e.left = time.Until(d)
	}
	return errors.New("executor close: a module is still compiling")
}

// TestExitBoundsExecutorClose: wctrd gives the executor's Close a deadline and
// says why it failed.
func TestExitBoundsExecutorClose(t *testing.T) {
	stuck := &stuckExecutor{}
	old := newExecutor
	newExecutor = func(o wazero.Options) engine.Executor {
		stuck.Executor = old(o)
		t.Cleanup(func() { stuck.Executor.Close(context.Background()) })
		return stuck
	}
	defer func() { newExecutor = old }()
	dir := shortDir(t)
	ready := make(chan string, 1)
	cmd := rootCmd(ready)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"-H", "unix://" + filepath.Join(dir, "d.sock"), "--data-root", filepath.Join(dir, "data")})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err, out.String())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if stuck.left <= 0 || stuck.left > 10*time.Second {
		t.Errorf("Close had %v left", stuck.left)
	}
	if !strings.Contains(out.String(), "a module is still compiling") {
		t.Errorf("the error of Close is not logged: %q", out.String())
	}
}

// TestSecondSignalEnds runs wctrd as a process, holds a request open so that
// its stop takes long, and sends SIGTERM twice.
func TestSecondSignalEnds(t *testing.T) {
	if sock := os.Getenv("WCTRD_TEST_SOCKET"); sock != "" {
		os.Args = []string{"wctrd", "-H", "unix://" + sock, "--data-root", sock + ".data"}
		main()
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM to send")
	}
	sock := filepath.Join(shortDir(t), "d.sock")
	// Not os.Args[0]: other tests replace os.Args.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "-test.run=^TestSecondSignalEnds$")
	cmd.Env = append(os.Environ(), "WCTRD_TEST_SOCKET="+sock)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer cmd.Process.Kill()

	wait := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
		}
	}
	var c net.Conn
	wait("wctrd does not listen", func() (ok bool) {
		var err error
		c, err = net.Dial("unix", sock)
		return err == nil
	})
	defer c.Close()
	fmt.Fprint(c, "POST /containers/create HTTP/1.1\r\nHost: d\r\nContent-Type: application/json\r\nContent-Length: 100\r\nExpect: 100-continue\r\n\r\n")
	c.SetReadDeadline(time.Now().Add(20 * time.Second))
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "HTTP/1.1 100 Continue\r\n" {
		t.Fatalf("%q %v", line, err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	wait("wctrd still listens", func() bool {
		probe, err := net.Dial("unix", sock)
		if err == nil {
			probe.Close()
		}
		return err != nil
	})
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
			t.Fatalf("wctrd ended with %v, not by the second signal", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wctrd ignored the second signal")
	}
}
