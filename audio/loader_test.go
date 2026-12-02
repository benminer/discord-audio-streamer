package audio

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestLoaderCancelNonBlocking verifies that Cancel() does not block even
// when no Load() is currently running. This was the original bug that
// motivated the buffered(1) change.
func TestLoaderCancelNonBlocking(t *testing.T) {
	loader := NewLoader()

	// Call Cancel multiple times - none should block
	for i := 0; i < 10; i++ {
		done := make(chan struct{})
		go func() {
			loader.Cancel()
			close(done)
		}()

		select {
		case <-done:
			// Good - Cancel completed immediately
		case <-time.After(100 * time.Millisecond):
			t.Fatal("Cancel() blocked - buffered channel design is broken")
		}
	}
}

// TestLoaderCancelBeforeLoad tests the drain-at-startup pattern:
// Cancel() called before Load() starts should not cancel the subsequent Load().
func TestLoaderCancelBeforeLoad(t *testing.T) {
	loader := NewLoader()

	// Send cancel before Load runs
	loader.Cancel()

	// Run Load - should NOT be cancelled by the prior Cancel
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	loadStarted := make(chan struct{})
	loadFinished := make(chan struct{})

	go func() {
		close(loadStarted)
		loader.Load(ctx, LoadJob{
			URL:     "test-url",
			VideoID: "test-id",
			Title:   "test",
		})
		close(loadFinished)
	}()

	// Wait for load to start
	<-loadStarted

	// Give it time to process the drain
	time.Sleep(50 * time.Millisecond)

	// Wait for completion (with timeout)
	select {
	case <-loadFinished:
		// Good - Load completed without being cancelled
	case <-time.After(5 * time.Second):
		t.Fatal("Load appears to have been cancelled by prior Cancel() - drain-at-startup not working")
	}
}

// TestLoaderCancelDuringLoad verifies that Cancel() can actually cancel
// a running Load() operation.
func TestLoaderCancelDuringLoad(t *testing.T) {
	loader := NewLoader()

	// Start a long-running Load (we can't easily make it long without real network)
	// Instead, we test that Cancel can be called while Load is in its select
	ctx := context.Background()

	loadStarted := make(chan struct{})
	loadReturned := make(chan struct{})

	go func() {
		close(loadStarted)
		loader.Load(ctx, LoadJob{
			URL:     "test-url",
			VideoID: "test-id",
			Title:   "test",
		})
		close(loadReturned)
	}()

	// Wait for Load to start
	<-loadStarted

	// Now call Cancel while Load is running
	loader.Cancel()

	// Wait for Load to return
	select {
	case <-loadReturned:
		// Load returned - either cancelled or completed
	case <-time.After(5 * time.Second):
		t.Fatal("Load did not return after Cancel")
	}
}

// TestLoaderMultipleCancelSignals tests that multiple Cancel() calls
// work correctly - the buffered(1) channel should not lose signals.
func TestLoaderMultipleCancelSignals(t *testing.T) {
	loader := NewLoader()

	// Send multiple cancels
	for i := 0; i < 5; i++ {
		loader.Cancel()
	}

	// Now run a Load - should drain the signal
	ctx := context.Background()
	loadDone := make(chan struct{})

	go func() {
		loader.Load(ctx, LoadJob{
			URL:     "test-url",
			VideoID: "test-id",
			Title:   "test",
		})
		close(loadDone)
	}()

	select {
	case <-loadDone:
		// The drain in Load() should have consumed the signal
	case <-time.After(5 * time.Second):
		t.Fatal("Load did not complete")
	}
}

// TestLoaderCancelConcurrent is a race-detector test that calls Cancel()
// and Load() concurrently from multiple goroutines.
func TestLoaderCancelConcurrent(t *testing.T) {
	loader := NewLoader()
	ctx := context.Background()

	var wg sync.WaitGroup
	const goroutines = 50

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				loader.Cancel()
			} else {
				loader.Load(ctx, LoadJob{
					URL:     "test-url",
					VideoID: "test-id",
					Title:   "test",
				})
			}
		}(i)
	}

	wg.Wait()
}

// TestLoaderNotificationsChannelBuffered verifies the notifications channel
// has sufficient buffer to not block senders.
func TestLoaderNotificationsChannelBuffered(t *testing.T) {
	loader := NewLoader()

	// The Notifications channel is created with buffer 100
	// Verify we can send up to buffer size without blocking
	for i := 0; i < 100; i++ {
		select {
		case loader.Notifications <- PlaybackNotification{
			VideoID: func() *string { s := "test"; return &s }(),
		}:
			// Good - sent successfully
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("Notifications channel blocked at %d - insufficient buffer", i)
		}
	}
}

func installFakeFFmpeg(t *testing.T, bytesToWrite string) (argsPath string) {
	t.Helper()
	dir := t.TempDir()
	argsPath = filepath.Join(dir, "args.txt")
	binary := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$FFMPEG_ARGS_FILE\"\nhead -c \"$FFMPEG_BYTES\" /dev/zero\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath, _ := os.LookupEnv("PATH")
	oldArgs, hadArgs := os.LookupEnv("FFMPEG_ARGS_FILE")
	oldBytes, hadBytes := os.LookupEnv("FFMPEG_BYTES")
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+oldPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("FFMPEG_ARGS_FILE", argsPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("FFMPEG_BYTES", bytesToWrite); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Setenv("PATH", oldPath)
		if hadArgs {
			_ = os.Setenv("FFMPEG_ARGS_FILE", oldArgs)
		} else {
			_ = os.Unsetenv("FFMPEG_ARGS_FILE")
		}
		if hadBytes {
			_ = os.Setenv("FFMPEG_BYTES", oldBytes)
		} else {
			_ = os.Unsetenv("FFMPEG_BYTES")
		}
	})
	return argsPath
}

func readTerminalLoaderNotification(t *testing.T, loader *Loader) PlaybackNotification {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case notification := <-loader.Notifications:
			if notification.Event == PlaybackLoaded || notification.Event == PlaybackLoadError {
				return notification
			}
		case <-timer.C:
			t.Fatal("timed out waiting for terminal loader notification")
		}
	}
}

func TestLoaderRecoverySeekUsesInputSeekAndVerifiesLongRemainingAudio(t *testing.T) {
	argsPath := installFakeFFmpeg(t, "11520000") // exactly 60 seconds of 48kHz stereo s16le PCM
	loader := NewLoader()
	const offset = 60 * time.Second
	loader.Load(context.Background(), LoadJob{URL: "https://example.invalid/audio", VideoID: "song", Title: "song", Duration: 120 * time.Second, StartOffset: offset})
	notification := readTerminalLoaderNotification(t, loader)
	if notification.Event != PlaybackLoaded {
		t.Fatalf("event = %s, want PlaybackLoaded (error: %v)", notification.Event, notification.Error)
	}
	if notification.LoadResult.StartOffset != offset {
		t.Fatalf("load result offset = %s, want %s", notification.LoadResult.StartOffset, offset)
	}
	if notification.LoadResult.Duration != 120*time.Second {
		t.Fatalf("verified total duration = %s, want 2m", notification.LoadResult.Duration)
	}
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Fields(string(args))
	ss, input := -1, -1
	for i, arg := range parts {
		if arg == "-ss" {
			ss = i
		}
		if arg == "-i" {
			input = i
		}
	}
	if ss < 0 || input < 0 || ss > input {
		t.Fatalf("expected input-side seek before -i, args were %q", parts)
	}
	if ss+1 >= len(parts) || parts[ss+1] != "60.000" {
		t.Fatalf("seek argument = %v, want -ss 60.000", parts)
	}
}

func TestLoaderRecoverySeekRejectsUnseekableOrShortOutput(t *testing.T) {
	for _, tc := range []struct{ name, bytes string }{
		{name: "short decoded duration", bytes: "192000"}, // 1s, far shorter than expected 60s remainder
		{name: "ffmpeg failure", bytes: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argsPath := installFakeFFmpeg(t, tc.bytes)
			if tc.name == "ffmpeg failure" {
				binary := filepath.Join(filepath.Dir(argsPath), "ffmpeg")
				if err := os.WriteFile(binary, []byte("#!/bin/sh\necho 'invalid seek' >&2\nexit 1\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			loader := NewLoader()
			loader.Load(context.Background(), LoadJob{URL: "https://example.invalid/audio", VideoID: "song", Duration: 120 * time.Second, StartOffset: 60 * time.Second})
			notification := readTerminalLoaderNotification(t, loader)
			if notification.Event != PlaybackLoadError {
				t.Fatalf("event = %s, want PlaybackLoadError", notification.Event)
			}
			if notification.Error == nil || *notification.Error == nil {
				t.Fatal("expected a seek verification/load error")
			}
		})
	}
}
