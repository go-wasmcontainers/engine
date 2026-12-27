// Package datalock lets one process at a time own a data root.
//
// The lock is the operating system's lock on an open file (flock on Unix,
// LockFileEx on Windows), so it goes away when its process dies, however it
// dies. The file stays: that it exists means nothing, and removing it under a
// running owner would let a second one lock a new file of the same name.
// Where there is no such lock (js, wasip1, plan9), Acquire fails with an
// error that wraps errors.ErrUnsupported.
package datalock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
)

// Name is the lock file, inside the data root.
const Name = "wctrd.lock"

// ErrInUse reports that another process holds the data root. No other failure
// wraps it: a root that cannot be locked is not known to be in use.
var ErrInUse = errors.New("another wctrd uses data root")

// poll is how often a held lock is tried again.
const poll = 100 * time.Millisecond

// Acquire locks root, creating it if needed, and returns the function that
// unlocks it. While another process holds it, Acquire calls waiting once and
// tries again until wait has passed or ctx is done.
func Acquire(ctx context.Context, root string, wait time.Duration, waiting func()) (release func(), err error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("cannot lock data root %s: %w", root, err)
	}
	l := flock.New(filepath.Join(root, Name))
	expired := time.After(wait)
	for first := true; ; first = false {
		locked, err := l.TryLock()
		if err != nil {
			return nil, fmt.Errorf("cannot lock data root %s: %w", root, err)
		}
		if locked {
			return func() { l.Unlock() }, nil
		}
		if first {
			waiting()
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w %s: %w", ErrInUse, root, context.Cause(ctx))
		case <-expired:
			return nil, fmt.Errorf("%w %s (still locked after %s). Stop it, or use another --data-root", ErrInUse, root, wait)
		case <-time.After(poll):
		}
	}
}
