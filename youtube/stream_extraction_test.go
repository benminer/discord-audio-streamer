package youtube

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// --- Bounded playlist/stream-extraction concurrency regression tests ---
//
// GetVideoStream now serializes concurrent yt-dlp invocations through a
// package-level 3-slot semaphore (streamExtractionSlots) and runs the
// process via exec.CommandContext so a canceled caller's process actually
// gets killed instead of leaking. These tests exercise that behavior
// end-to-end against a fake "yt-dlp" binary (installed via PATH override)
// rather than the network or a real yt-dlp install.
//
// GetVideoStream now also wraps every caller's context in an internal 25s
// deadline, so a context.Background() caller cannot queue for a slot
// forever. Queue-head priority/fairness (so a single interactive request
// isn't starved behind a burst of bulk/background ones) is being designed
// as a controller-layer concern (ensureStreamResolution / queue scheduling)
// rather than inside the raw semaphore — those get their own tests in the
// controller package once that API is settled, not here.

// fakeYtDlpScript is a POSIX sh script standing in for yt-dlp. It dispatches
// on the (synthetic) video ID encoded in the trailing URL argument:
//   - "fail-*"   -> exits 1 immediately with a message on stderr.
//   - "hang-*"   -> sleeps 60s (expected to be killed via ctx cancellation).
//   - "slow-N-*" -> sleeps N seconds, then succeeds.
//   - anything else -> succeeds immediately.
//
// On success it prints exactly the fake stream URL to stdout (GetVideoStream
// treats the entire trimmed combined output as the URL).
//
// Side channels (all optional, enabled via env vars so tests can observe
// what actually ran without the stdout/exit-code channel):
//   - MARKER_DIR: on start, touches "$MARKER_DIR/<sanitized-id>.started"
//     before doing anything else — proves this specific request's process
//     actually launched.
//   - ACTIVE_DIR: creates "$ACTIVE_DIR/<pid>" on start and removes it just
//     before a normal (non-killed) exit — lets a Go-side poller count how
//     many fake yt-dlp processes are concurrently running. Note: a killed
//     (SIGKILL) process cannot run this cleanup, so ACTIVE_DIR counts are
//     only meaningful in tests where nothing gets killed mid-flight.
const fakeYtDlpScript = `#!/bin/sh
url=""
for arg in "$@"; do
  url="$arg"
done
id="${url#*v=}"
safe_id=$(printf '%s' "$id" | tr -c 'A-Za-z0-9._-' '_')

if [ -n "$MARKER_DIR" ]; then
  : > "$MARKER_DIR/$safe_id.started"
fi
if [ -n "$ACTIVE_DIR" ]; then
  mkdir "$ACTIVE_DIR/$$" 2>/dev/null
fi

case "$id" in
  fail-*)
    echo "synthetic failure for $id" >&2
    [ -n "$ACTIVE_DIR" ] && rmdir "$ACTIVE_DIR/$$" 2>/dev/null
    exit 1
    ;;
  hang-*)
    sleep 60
    [ -n "$ACTIVE_DIR" ] && rmdir "$ACTIVE_DIR/$$" 2>/dev/null
    exit 0
    ;;
  slow-*)
    rest="${id#slow-}"
    secs="${rest%%-*}"
    sleep "$secs"
    ;;
esac

[ -n "$ACTIVE_DIR" ] && rmdir "$ACTIVE_DIR/$$" 2>/dev/null
echo "https://fake.stream.url/$id"
`

// installFakeYtDlp writes fakeYtDlpScript to a temp directory and prepends
// that directory to PATH for the duration of the test, so
// exec.CommandContext(ctx, "yt-dlp", ...) resolves to it instead of a real
// yt-dlp binary or the network. PATH is process-global, so this relies on
// youtube package tests never running with t.Parallel().
func installFakeYtDlp(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "yt-dlp")
	if err := os.WriteFile(path, []byte(fakeYtDlpScript), 0o755); err != nil {
		t.Fatalf("write fake yt-dlp: %v", err)
	}
	oldPath := os.Getenv("PATH")
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+oldPath); err != nil {
		t.Fatalf("set PATH: %v", err)
	}
	t.Cleanup(func() {
		os.Setenv("PATH", oldPath)
	})
}

func setTestEnv(t *testing.T, key, value string) {
	t.Helper()
	old, had := os.LookupEnv(key)
	if err := os.Setenv(key, value); err != nil {
		t.Fatalf("set %s: %v", key, err)
	}
	t.Cleanup(func() {
		if had {
			os.Setenv(key, old)
		} else {
			os.Unsetenv(key)
		}
	})
}

// occupySlots starts n concurrent "hang-*" GetVideoStream calls, each on its
// own cancelable context, and waits for them to actually acquire a semaphore
// slot and launch the fake process before returning. The returned cancel
// functions let a test release exactly one occupant at a time; release
// waits for every occupant to actually return (so the next test starts with
// a guaranteed-empty semaphore, since streamExtractionSlots is shared
// package state).
func occupySlots(t *testing.T, n int, markerDir string) (cancels []context.CancelFunc, release func()) {
	t.Helper()
	var wg sync.WaitGroup
	cancels = make([]context.CancelFunc, n)
	for i := 0; i < n; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancels[i] = cancel
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = GetVideoStream(ctx, VideoResponse{VideoID: fmt.Sprintf("hang-occ-%d", i)})
		}(i)
	}
	// Wait for all n to actually launch their fake process (proven via the
	// marker file), rather than guessing a sleep duration.
	for i := 0; i < n; i++ {
		waitForMarker(t, markerDir, fmt.Sprintf("hang-occ-%d", i), 2*time.Second)
	}
	release = func() {
		for _, cancel := range cancels {
			cancel()
		}
		wg.Wait()
	}
	return cancels, release
}

func waitForMarker(t *testing.T, markerDir, videoID string, timeout time.Duration) {
	t.Helper()
	path := filepath.Join(markerDir, videoID+".started")
	deadline := time.After(timeout)
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("marker for %q never appeared within %v — yt-dlp never launched", videoID, timeout)
		case <-ticker.C:
		}
	}
}

func markerExists(markerDir, videoID string) bool {
	_, err := os.Stat(filepath.Join(markerDir, videoID+".started"))
	return err == nil
}

// TestGetVideoStreamBoundsConcurrencyToThreeSlots verifies that no more than
// 3 fake yt-dlp processes are ever running at once, and that the bound
// actually serializes work: 6 one-second requests must take roughly two
// batches (~2s), not one (~1s, unbounded) or six (~6s, fully serialized).
func TestGetVideoStreamBoundsConcurrencyToThreeSlots(t *testing.T) {
	installFakeYtDlp(t)
	activeDir := t.TempDir()
	setTestEnv(t, "ACTIVE_DIR", activeDir)

	const n = 6
	var maxActive int
	var maxMu sync.Mutex
	pollStop := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-pollStop:
				return
			case <-ticker.C:
				entries, err := os.ReadDir(activeDir)
				if err != nil {
					continue
				}
				maxMu.Lock()
				if len(entries) > maxActive {
					maxActive = len(entries)
				}
				maxMu.Unlock()
			}
		}
	}()

	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := GetVideoStream(context.Background(), VideoResponse{VideoID: fmt.Sprintf("slow-1-%d", i)}); err != nil {
				t.Errorf("request %d failed: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)
	close(pollStop)
	<-pollDone

	maxMu.Lock()
	got := maxActive
	maxMu.Unlock()
	if got > 3 {
		t.Errorf("observed %d concurrent yt-dlp processes, want at most 3", got)
	}
	if got < 2 {
		t.Errorf("observed only %d concurrent yt-dlp process(es) — the poller likely missed the window; test is inconclusive", got)
	}
	if elapsed < 1500*time.Millisecond {
		t.Errorf("6 one-second requests completed in %v — looks unbounded (want ~2s for two batches of 3)", elapsed)
	}
	if elapsed > 4*time.Second {
		t.Errorf("6 one-second requests took %v — looks serialized one-at-a-time (want ~2s for two batches of 3)", elapsed)
	}
}

// TestGetVideoStreamQueuedRequestCanceledNeverRuns verifies that a request
// canceled while still queued (all slots held by others) returns
// context.Canceled and never actually invokes yt-dlp at all.
func TestGetVideoStreamQueuedRequestCanceledNeverRuns(t *testing.T) {
	installFakeYtDlp(t)
	markerDir := t.TempDir()
	setTestEnv(t, "MARKER_DIR", markerDir)

	_, release := occupySlots(t, 3, markerDir)
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := GetVideoStream(ctx, VideoResponse{VideoID: "queued-cancel-test"})
		done <- err
	}()

	// Give it time to actually reach the blocked acquire (it cannot proceed:
	// all 3 slots are held by the occupiers).
	time.Sleep(150 * time.Millisecond)
	if markerExists(markerDir, "queued-cancel-test") {
		t.Fatal("a still-queued request already invoked yt-dlp before its slot was ever free")
	}

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("GetVideoStream returned %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("GetVideoStream did not return after its context was canceled while queued")
	}

	if markerExists(markerDir, "queued-cancel-test") {
		t.Fatal("a request canceled before acquiring a slot still invoked yt-dlp")
	}
}

// TestGetVideoStreamActiveRequestCanceledKillsProcessAndReleasesSlot verifies
// that canceling a request that is already running (not queued) actually
// kills the underlying process (returns promptly instead of waiting out a
// 60s hang) and releases its semaphore slot immediately, rather than
// leaking it until some later timeout.
func TestGetVideoStreamActiveRequestCanceledKillsProcessAndReleasesSlot(t *testing.T) {
	installFakeYtDlp(t)
	markerDir := t.TempDir()
	setTestEnv(t, "MARKER_DIR", markerDir)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := GetVideoStream(ctx, VideoResponse{VideoID: "hang-active"})
		done <- err
	}()

	waitForMarker(t, markerDir, "hang-active", 2*time.Second) // confirm it actually acquired a slot and started
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got err=%v, want context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("GetVideoStream took %v to return after canceling an active request — the process was not promptly killed (its fake sleep is 60s)", elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("GetVideoStream did not return after canceling an active request — the process was never killed")
	}

	// The released slot must be immediately usable: three concurrent fast
	// requests should all complete quickly if the slot truly freed up.
	var wg sync.WaitGroup
	errs := make([]error, 3)
	batchStart := time.Now()
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = GetVideoStream(context.Background(), VideoResponse{VideoID: fmt.Sprintf("slow-0-post-cancel-%d", i)})
		}(i)
	}
	wg.Wait()
	if elapsed := time.Since(batchStart); elapsed > 3*time.Second {
		t.Fatalf("three post-cancellation requests took %v to complete — the canceled request's slot was not released promptly", elapsed)
	}
	for i, err := range errs {
		if err != nil {
			t.Errorf("post-cancellation request %d failed: %v", i, err)
		}
	}
}

// TestGetVideoStreamQueuedRequestsMakeProgressAsSlotsFree verifies only that
// queued requests actually complete once slots become available — not in
// what order. Go's channel-waiter wakeup order is not a documented language
// guarantee, so asserting a specific arrival order against the raw
// semaphore would pin an implementation detail rather than a contract.
// Any notion of queue-head priority/fairness belongs at the controller
// layer (ensureStreamResolution / queue scheduling), not here.
func TestGetVideoStreamQueuedRequestsMakeProgressAsSlotsFree(t *testing.T) {
	installFakeYtDlp(t)
	markerDir := t.TempDir()
	setTestEnv(t, "MARKER_DIR", markerDir)

	cancels, release := occupySlots(t, 3, markerDir)
	defer release()

	const n = 2
	order := make(chan string, n)
	go func() {
		_, _ = GetVideoStream(context.Background(), VideoResponse{VideoID: "slow-0-queue-a"})
		order <- "A"
	}()
	go func() {
		_, _ = GetVideoStream(context.Background(), VideoResponse{VideoID: "slow-0-queue-b"})
		order <- "B"
	}()
	time.Sleep(100 * time.Millisecond) // both now queued, waiting on the same 3 held slots

	for _, cancel := range cancels {
		cancel()
	}

	seen := map[string]bool{}
	for i := 0; i < n; i++ {
		select {
		case id := <-order:
			seen[id] = true
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d of %d queued requests completed after slots freed, want both", len(seen), n)
		}
	}
	if !seen["A"] || !seen["B"] {
		t.Fatalf("queued requests that completed: %v, want both A and B", seen)
	}
}

// TestGetVideoStreamFailureRetriesHoldTheSameSlot verifies that a
// persistently failing request retries (up to 3 attempts) while holding a
// single slot the whole time — it does not release and re-acquire a slot
// between attempts, and does not leak a slot on final failure.
func TestGetVideoStreamFailureRetriesHoldTheSameSlot(t *testing.T) {
	installFakeYtDlp(t)
	markerDir := t.TempDir()
	setTestEnv(t, "MARKER_DIR", markerDir)

	_, err := GetVideoStream(context.Background(), VideoResponse{VideoID: "fail-always"})
	if err == nil {
		t.Fatal("expected an error for a persistently failing video, got nil")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got context error %v for an uncanceled request, want the yt-dlp failure surfaced", err)
	}

	// The slot must not have leaked: three fresh requests should all
	// complete quickly right after.
	var wg sync.WaitGroup
	errs := make([]error, 3)
	start := time.Now()
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = GetVideoStream(context.Background(), VideoResponse{VideoID: fmt.Sprintf("slow-0-post-fail-%d", i)})
		}(i)
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("three requests after a failed one took %v — a slot likely leaked on failure", elapsed)
	}
	for i, err := range errs {
		if err != nil {
			t.Errorf("post-failure request %d failed: %v", i, err)
		}
	}
}

// TestGetVideoStreamSuccessReturnsFakeStreamURL is a sanity check that the
// fake yt-dlp harness itself is wired correctly: a successful run's trimmed
// stdout becomes the StreamURL, matching GetVideoStream's real parsing.
func TestGetVideoStreamSuccessReturnsFakeStreamURL(t *testing.T) {
	installFakeYtDlp(t)

	stream, err := GetVideoStream(context.Background(), VideoResponse{VideoID: "slow-0-ok", Title: "t"})
	if err != nil {
		t.Fatalf("GetVideoStream: %v", err)
	}
	if want := "https://fake.stream.url/slow-0-ok"; stream.StreamURL != want {
		t.Fatalf("StreamURL = %q, want %q", stream.StreamURL, want)
	}
}

// TestGetVideoStreamCancellationNotBlockedByInheritedPipeInGrandchild
// verifies that canceling an in-flight request is bounded by cmd.WaitDelay
// even though the "hang-*" fake script's long sleep runs as a grandchild
// (the fake yt-dlp's own sh process forks sleep, which inherits yt-dlp's
// stdout/stderr pipe). Killing the direct child (yt-dlp/sh) alone does not
// close that inherited pipe — the still-running grandchild keeps writing
// to/holding it open — so without WaitDelay forcibly closing the pipes,
// CombinedOutput() would block until the grandchild itself exits (here,
// the full fake 60s sleep) regardless of the parent having been killed.
// Real yt-dlp can similarly spawn ffmpeg as a child process, so this is
// not a purely synthetic concern.
func TestGetVideoStreamCancellationNotBlockedByInheritedPipeInGrandchild(t *testing.T) {
	installFakeYtDlp(t)
	markerDir := t.TempDir()
	setTestEnv(t, "MARKER_DIR", markerDir)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := GetVideoStream(ctx, VideoResponse{VideoID: "hang-pipe-grandchild"})
		done <- err
	}()

	waitForMarker(t, markerDir, "hang-pipe-grandchild", 2*time.Second) // the sh process (and its sleep grandchild) are running
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got err=%v, want context.Canceled", err)
		}
		// The underlying fake sleep is 60s; returning well under that proves
		// the wait wasn't held hostage by the still-running grandchild.
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("GetVideoStream took %v after cancellation — the inherited pipe in a grandchild process blocked the bounded wait", elapsed)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("GetVideoStream never returned — it appears to have blocked on the grandchild's inherited pipe for the full fake 60s hang")
	}
}
