package container

import (
	"context"
	"errors"
	"testing"
)

// TestStreamDeliversOutputWrittenBeforeTheCancel: a detach cancels the
// stream's context. When output written before the cancel and the
// cancellation are both ready, the select picks at random; the output must
// still be delivered, every time (engine#56).
func TestStreamDeliversOutputWrittenBeforeTheCancel(t *testing.T) {
	for i := 0; i < 200; i++ {
		c := &Container{logs: newLogs(1 << 20), changed: make(chan struct{})}
		c.logs.append(Stdout, []byte("one"))
		ctx, cancel := context.WithCancel(context.Background())
		var got []string
		err := c.Subscribe(true).Stream(ctx, func(r Record) error {
			got = append(got, string(r.Data))
			if len(got) == 1 {
				// Written, then cancelled, while the stream is delivering:
				// both channels are ready when it reaches the select.
				c.logs.append(Stdout, []byte("two"))
				cancel()
			}
			return nil
		})
		if err != context.Canceled {
			t.Fatalf("round %d: error %v", i, err)
		}
		if len(got) != 2 || got[1] != "two" {
			t.Fatalf("round %d: delivered %q, lost the output written before the cancel", i, got)
		}
		cancel()
	}
}

// TestStreamDrainStopsOnWriteError: a write that fails while the stream
// drains after the cancel ends it with that error, not the cancellation.
func TestStreamDrainStopsOnWriteError(t *testing.T) {
	boom := errors.New("write failed")
	for i := 0; i < 200; i++ {
		c := &Container{logs: newLogs(1 << 20), changed: make(chan struct{})}
		c.logs.append(Stdout, []byte("one"))
		ctx, cancel := context.WithCancel(context.Background())
		n := 0
		err := c.Subscribe(true).Stream(ctx, func(r Record) error {
			n++
			if n == 1 {
				c.logs.append(Stdout, []byte("two"))
				cancel()
				return nil
			}
			return boom
		})
		cancel()
		// "two" is delivered either by the loop or by the drain: both fail.
		if err != boom {
			t.Fatalf("round %d: error %v, want the write error", i, err)
		}
	}
}
