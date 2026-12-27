package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestListenerRemovesItsSocketOnce: a listener is closed by the server and by
// serve, and the second time the path may be another daemon's.
func TestListenerRemovesItsSocketOnce(t *testing.T) {
	sock := filepath.Join(shortDir(t), "d.sock")
	first, err := listenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatal("socket left behind:", err)
	}
	second, err := listenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	first.Close()
	if _, err := os.Lstat(sock); err != nil {
		t.Fatal("the second close removed the successor's socket:", err)
	}
}

// TestStoppingDaemonKeepsSuccessorSocket stops a daemon while a client holds a
// request open, starts a second daemon on the same socket, and checks that the
// first one, once it has finished stopping, has left the second one's socket in
// place.
func TestStoppingDaemonKeepsSuccessorSocket(t *testing.T) {
	dir := shortDir(t)
	sock := filepath.Join(dir, "d.sock")
	start := func(data string) (context.CancelFunc, chan error) {
		t.Helper()
		ready := make(chan string, 1)
		cmd := rootCmd(ready)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"-H", "unix://" + sock, "--data-root", filepath.Join(dir, data)})
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() { done <- cmd.ExecuteContext(ctx) }()
		select {
		case <-ready:
		case err := <-done:
			t.Fatal(err, out.String())
		}
		return cancel, done
	}

	stopFirst, firstDone := start("a")
	// A request whose body never comes: the handler waits for it, and
	// http.Server.Shutdown waits for the handler.
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "POST /containers/create HTTP/1.1\r\nHost: d\r\nContent-Type: application/json\r\nContent-Length: 100\r\nExpect: 100-continue\r\n\r\n")
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	// The server says "continue" when the handler starts reading.
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "HTTP/1.1 100 Continue\r\n" {
		t.Fatalf("%q %v", line, err)
	}
	stopFirst()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		probe, err := net.Dial("unix", sock)
		if err != nil {
			break
		}
		probe.Close()
		if time.Now().After(deadline) {
			t.Fatal("the first daemon still listens")
		}
	}
	select {
	case err := <-firstDone:
		t.Fatal("the first daemon did not wait for its client:", err)
	default:
	}

	stopSecond, secondDone := start("b")
	c.Close()
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sock); err != nil {
		t.Error("the first daemon removed the second one's socket:", err)
	}
	if probe, err := net.Dial("unix", sock); err != nil {
		t.Error("the second daemon cannot be reached:", err)
	} else {
		probe.Close()
	}
	stopSecond()
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Error("socket left behind:", err)
	}
}
