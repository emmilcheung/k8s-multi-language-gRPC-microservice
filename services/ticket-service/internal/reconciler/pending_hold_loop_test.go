package reconciler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

type countingRecoverer struct {
	calls atomic.Int32
	err   error
}

func (c *countingRecoverer) RecoverPendingHolds(context.Context, time.Duration) (int, error) {
	c.calls.Add(1)
	return 0, c.err
}

func TestRunPendingHoldRecovery_ShouldRunRepeatedlyAndStopOnCancel(t *testing.T) {
	rec := &countingRecoverer{err: errors.New("transient")} // a failing pass must not stop the loop
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunPendingHoldRecovery(ctx, rec, 10*time.Millisecond, zap.NewNop())
		close(done)
	}()

	deadline := time.After(5 * time.Second)
	for rec.calls.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("recovery ran %d times, want at least 3", rec.calls.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery loop did not stop after cancel")
	}
	after := rec.calls.Load()
	time.Sleep(50 * time.Millisecond)
	if got := rec.calls.Load(); got != after {
		t.Fatalf("recovery kept running after stop: %d -> %d", after, got)
	}
}
