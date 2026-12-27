package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

type closeFunc struct {
	net.Listener
	close func()
}

func (c closeFunc) Close() error { c.close(); return nil }

// The file goes before the socket closes: afterwards another daemon may find
// the socket unanswered and put its own at the path.
func TestSocketRemovedBeforeClose(t *testing.T) {
	path := filepath.Join(shortDir(t), "s")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	own, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	l := &socketListener{path: path, own: own, Listener: closeFunc{close: func() {
		closed = true
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Error("closed with the socket file still there:", err)
		}
	}}}
	l.Close()
	if !closed {
		t.Fatal("the listener was not closed")
	}
}

// A listener whose file was replaced leaves the other one alone.
func TestListenerKeepsAnotherSocket(t *testing.T) {
	sock := filepath.Join(shortDir(t), "d.sock")
	first, err := listenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(sock); err != nil {
		t.Fatal(err)
	}
	second, err := listenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	first.Close()
	if _, err := os.Lstat(sock); err != nil {
		t.Fatal("removed another listener's socket:", err)
	}
}

// serve leaves no socket behind even when the server never got to it.
func TestServeClosesListenerItself(t *testing.T) {
	defer func(f func(*http.Server, net.Listener) error) { serveHTTP = f }(serveHTTP)
	never := make(chan struct{})
	t.Cleanup(func() { close(never) })
	serveHTTP = func(*http.Server, net.Listener) error {
		<-never
		return http.ErrServerClosed
	}
	dir := shortDir(t)
	sock := filepath.Join(dir, "d.sock")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	cmd := rootCmd(nil)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"-H", "unix://" + sock, "--data-root", filepath.Join(dir, "data")})
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatal(err, out.String())
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatal("socket left behind:", err)
	}
}
