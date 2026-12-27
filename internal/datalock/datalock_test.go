package datalock

import (
	"bufio"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func mustNotWait(t *testing.T) func() {
	return func() { t.Error("waited for a free data root") }
}

func TestAcquire(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	release, err := Acquire(context.Background(), root, 0, mustNotWait(t))
	if err != nil {
		t.Fatal(err)
	}

	waited := 0
	start := time.Now()
	_, err = Acquire(context.Background(), root, 3*poll, func() { waited++ })
	if !errors.Is(err, ErrInUse) || !strings.Contains(err.Error(), "another wctrd uses data root "+root) {
		t.Fatalf("held: %v", err)
	}
	if d := time.Since(start); d < 3*poll || waited != 1 {
		t.Fatalf("waited %s, told %d times", d, waited)
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, err = Acquire(ctx, root, time.Hour, cancel)
	if !errors.Is(err, ErrInUse) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}

	// The holder stops while the next one waits.
	next, err := Acquire(context.Background(), root, time.Minute, release)
	if err != nil {
		t.Fatal(err)
	}
	next()
	// The file is left there, and locks nothing by itself.
	if _, err := os.Stat(filepath.Join(root, Name)); err != nil {
		t.Fatal(err)
	}
	again, err := Acquire(context.Background(), root, 0, mustNotWait(t))
	if err != nil {
		t.Fatal(err)
	}
	again()
}

// A root that cannot be locked is neither in use nor locked.
func TestAcquireError(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "plain")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Each root, and the path that could not be used.
	roots := map[string]string{file: file}
	if runtime.GOOS != "windows" {
		// A lock file that cannot be opened.
		root := filepath.Join(dir, "data")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(dir, "missing", "x"), filepath.Join(root, Name)); err != nil {
			t.Fatal(err)
		}
		roots[root] = filepath.Join(root, Name)
	}
	for root, path := range roots {
		// No wait: a failure taken for a held lock must not hang the test.
		release, err := Acquire(context.Background(), root, 0, mustNotWait(t))
		if release != nil || err == nil || errors.Is(err, ErrInUse) ||
			!strings.Contains(err.Error(), "cannot lock data root "+root) {
			t.Fatalf("%s: %v", root, err)
		}
		var failed *fs.PathError
		if !errors.As(err, &failed) || failed.Path != path {
			t.Fatalf("%s: %v, want the failure of %s", root, err, path)
		}
	}
}

const holdEnv = "DATALOCK_TEST_HOLD"

// TestHold is not a test: it is the process TestReleasedOnKill kills.
func TestHold(t *testing.T) {
	root := os.Getenv(holdEnv)
	if root == "" {
		t.Skip("run by TestReleasedOnKill")
	}
	if _, err := Acquire(context.Background(), root, 0, mustNotWait(t)); err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString("locked\n")
	time.Sleep(time.Minute)
}

func TestReleasedOnKill(t *testing.T) {
	root := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHold$")
	cmd.Env = append(os.Environ(), holdEnv+"="+root)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	// -test.v may print before the line.
	lines := bufio.NewScanner(out)
	for lines.Scan() && lines.Text() != "locked" {
	}
	if lines.Text() != "locked" {
		t.Fatal("the holder did not lock", lines.Err())
	}
	if _, err := Acquire(context.Background(), root, 0, func() {}); !errors.Is(err, ErrInUse) {
		t.Fatalf("held by another process: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil { // SIGKILL
		t.Fatal(err)
	}
	cmd.Wait()
	release, err := Acquire(context.Background(), root, 0, mustNotWait(t))
	if err != nil {
		t.Fatal(err)
	}
	release()
}
