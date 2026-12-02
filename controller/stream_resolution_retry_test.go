package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"beatbot/youtube"
)

func TestResolveStreamWhileQueuedRetriesBusyThenSucceeds(t *testing.T) {
	var attempts atomic.Int32
	want := &youtube.YoutubeStream{StreamURL: "https://fresh.example/audio", VideoID: "v1"}
	got, err := resolveStreamWhileQueued(context.Background(), func() bool { return true }, func(context.Context) (*youtube.YoutubeStream, error) {
		if attempts.Add(1) == 1 {
			return nil, youtube.ErrStreamBusy
		}
		return want, nil
	})
	if err != nil {
		t.Fatalf("resolveStreamWhileQueued() error = %v", err)
	}
	if got != want {
		t.Fatalf("stream = %#v, want refreshed stream %#v", got, want)
	}
	if attempts.Load() != 2 {
		t.Fatalf("resolver attempts = %d, want 2", attempts.Load())
	}
}

func TestResolveStreamWhileQueuedStopsAfterItemRemoval(t *testing.T) {
	var attempts atomic.Int32
	var stillQueuedCalls atomic.Int32
	got, err := resolveStreamWhileQueued(context.Background(), func() bool {
		return stillQueuedCalls.Add(1) == 1
	}, func(context.Context) (*youtube.YoutubeStream, error) {
		attempts.Add(1)
		return nil, youtube.ErrStreamBusy
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled after removal", err)
	}
	if got != nil {
		t.Fatalf("stream = %#v, want nil", got)
	}
	if attempts.Load() != 1 {
		t.Fatalf("resolver attempts = %d, want no retry after item removal", attempts.Load())
	}
}

func TestResolveStreamWhileQueuedStopsOnEpochCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var attempts atomic.Int32
	got, err := resolveStreamWhileQueued(ctx, func() bool { return true }, func(context.Context) (*youtube.YoutubeStream, error) {
		attempts.Add(1)
		cancel() // Simulate epoch invalidation while waiting for the extractor.
		return nil, youtube.ErrStreamBusy
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if got != nil {
		t.Fatalf("stream = %#v, want nil", got)
	}
	if attempts.Load() != 1 {
		t.Fatalf("resolver attempts = %d, want no retry after cancellation", attempts.Load())
	}
}

func TestResolveStreamWhileQueuedWaitIsCancellable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var attempts atomic.Int32
	done := make(chan error, 1)
	go func() {
		_, err := resolveStreamWhileQueued(ctx, func() bool { return true }, func(context.Context) (*youtube.YoutubeStream, error) {
			attempts.Add(1)
			return nil, youtube.ErrStreamBusy
		})
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for attempts.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("resolution did not stop after epoch context cancellation")
	}
	if attempts.Load() != 1 {
		t.Fatalf("resolver attempts = %d, want 1", attempts.Load())
	}
}
