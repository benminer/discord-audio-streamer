package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"gopkg.in/hraban/opus.v2"
)

// TestPlayerIsPlayingInitial verifies a fresh Player reports not playing.
func TestPlayerIsPlayingInitial(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	if p.IsPlaying() {
		t.Error("expected IsPlaying()=false on a fresh Player")
	}
}

// TestPlayerGetPositionNotPlaying verifies GetPosition returns 0 when idle.
func TestPlayerGetPositionNotPlaying(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	if got := p.GetPosition(); got != 0 {
		t.Errorf("GetPosition() = %v, want 0 when not playing", got)
	}
}

// TestPlayerIsPlayingAtomicStoreLoad verifies Store/Load round-trip is correct.
// This is the core of the *bool → atomic.Bool migration.
func TestPlayerIsPlayingAtomicStoreLoad(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	if p.IsPlaying() {
		t.Error("initial: want false")
	}

	p.playing.Store(true)
	if !p.IsPlaying() {
		t.Error("after Store(true): want true")
	}

	p.playing.Store(false)
	if p.IsPlaying() {
		t.Error("after Store(false): want false")
	}
}

// TestPlayerIsPlayingConcurrent is a race-detector test. It hammers IsPlaying()
// from many goroutines while the playing flag is toggled concurrently.
// Run with: go test -race ./audio/...
func TestPlayerIsPlayingConcurrent(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	var wg sync.WaitGroup
	const goroutines = 50

	// Writers: toggle playing flag
	for i := 0; i < goroutines/2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p.playing.Store(i%2 == 0)
		}(i)
	}

	// Readers: call IsPlaying concurrently
	for i := 0; i < goroutines/2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = p.IsPlaying()
		}()
	}

	wg.Wait()
}

// TestPlayerGetPositionConcurrent is a race-detector test for GetPosition(),
// which reads the atomic playing flag from outside the play loop.
func TestPlayerGetPositionConcurrent(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	var wg sync.WaitGroup
	const goroutines = 50

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%3 == 0 {
				p.playing.Store(true)
			} else if i%3 == 1 {
				p.playing.Store(false)
			} else {
				_ = p.GetPosition()
			}
		}(i)
	}
	wg.Wait()
}

// TestPlayerStopIsLockfree verifies Stop() completes without blocking even
// when p.mutex is held externally. This was a concern flagged in review —
// if Stop() ever acquired p.mutex, calling it from recovery (while Play()
// holds the same mutex) would deadlock.
func TestPlayerStopIsLockfree(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	// Hold the play mutex as Play() would for the entire song duration
	p.mutex.Lock()
	defer p.mutex.Unlock()

	done := make(chan struct{})
	go func() {
		p.Stop() // must not block on p.mutex
		close(done)
	}()

	select {
	case <-done:
		// good — Stop() completed without acquiring the mutex
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Stop() blocked while mutex was held — potential deadlock in recovery path")
	}

	if !p.stopping.Load() {
		t.Error("stopping flag not set after Stop()")
	}
}

// --- safeSendOpus bounded-cancellation regression tests ---
//
// Incident: a voice disconnect while inline TTS was sending left playback
// stalled. safeSendOpus's `vc.OpusSend <- data` had no timeout, so a
// goroutine parked there on a full-but-not-closed channel (the state left
// by an abandoned, not-yet-torn-down connection) never returns — Stop()
// setting the atomic flag is never observed because nothing re-checks it.
// These tests pin safeSendOpus to a bounded wait so a blocked send always
// returns in finite time, in addition to the pre-existing closed-channel
// and happy-path behavior.

// TestSafeSendOpusStopUnblocksBlockedSend verifies that closing the stop
// channel wakes a goroutine parked in safeSendOpusStop immediately, instead
// of making it wait out the 2-second timeout fallback. This is the real
// cancellation path Stop() uses via Player.stopSignal.
func TestSafeSendOpusStopUnblocksBlockedSend(t *testing.T) {
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}
	vc.OpusSend <- []byte{0x01} // fill and never drain

	stop := make(chan struct{})
	done := make(chan bool, 1)
	start := time.Now()
	go func() {
		done <- safeSendOpusStop(vc, stop, nil, []byte{0x02})
	}()

	time.Sleep(50 * time.Millisecond)
	close(stop)

	select {
	case sent := <-done:
		if sent {
			t.Error("expected safeSendOpusStop to report failure once stop is closed")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("safeSendOpusStop took %v to react to stop — expected it to beat the 2s timeout fallback", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("safeSendOpusStop ignored its stop channel and blocked until the timeout")
	}
}

// TestSafeSendOpusReturnsOnBlockedChannel verifies safeSendOpus (no stop
// channel available) falls back to the bounded timeout rather than blocking
// forever on a full channel that nothing is draining.
func TestSafeSendOpusReturnsOnBlockedChannel(t *testing.T) {
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}
	// Fill the channel and never drain it, simulating an abandoned connection.
	vc.OpusSend <- []byte{0x01}

	done := make(chan bool, 1)
	go func() {
		done <- safeSendOpus(vc, []byte{0x02})
	}()

	select {
	case sent := <-done:
		if sent {
			t.Error("expected safeSendOpus to report failure on a blocked channel, got success")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("safeSendOpus blocked indefinitely on a full OpusSend channel — " +
			"this is the exact hang that stalls playback after a disconnect during TTS")
	}
}

// TestSafeSendOpusClosedChannelReturnsFalse verifies the pre-existing
// recovered-panic behavior still holds: sending on a closed OpusSend channel
// (the clean teardown case) must not panic and must report failure.
func TestSafeSendOpusClosedChannelReturnsFalse(t *testing.T) {
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte)}
	close(vc.OpusSend)

	done := make(chan bool, 1)
	go func() {
		done <- safeSendOpus(vc, []byte{0x02})
	}()

	select {
	case sent := <-done:
		if sent {
			t.Error("expected safeSendOpus to report failure on a closed channel, got success")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("safeSendOpus blocked on a closed OpusSend channel")
	}
}

// TestSafeSendOpusSuccessfulSend verifies the ordinary happy path still
// works: a healthy, drained channel accepts the frame and returns true.
func TestSafeSendOpusSuccessfulSend(t *testing.T) {
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}

	sent := safeSendOpus(vc, []byte{0x03})
	if !sent {
		t.Fatal("expected safeSendOpus to succeed on a healthy channel")
	}
	select {
	case frame := <-vc.OpusSend:
		if len(frame) != 1 || frame[0] != 0x03 {
			t.Errorf("unexpected frame delivered: %v", frame)
		}
	default:
		t.Fatal("expected frame to be delivered to OpusSend")
	}
}

// TestPlayerIsPausedInitial verifies a fresh Player reports not paused.
func TestPlayerIsPausedInitial(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	if p.IsPaused() {
		t.Error("expected IsPaused()=false on a fresh Player")
	}
}

// --- WaitStopped / invocation-lifecycle regression tests ---
//
// Recovery needs to know when a Player's current Play() invocation has
// actually released its lock (so a stale, still-draining voice send can't
// get clobbered by a fresh join). WaitStopped is the contract for that.
// These tests exercise it against real Play() invocations rather than
// asserting on activeDone/stopSignal internals directly.

// fakeInfiniteReader streams full-size silent frames forever, standing in
// for a song whose ffmpeg output keeps arriving (as opposed to EOF) so a
// test can control exactly when Play() exits via Stop().
type fakeInfiniteReader struct{}

func (fakeInfiniteReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func (fakeInfiniteReader) Close() error { return nil }

// TestWaitStoppedNoActiveInvocationReturnsImmediately verifies WaitStopped
// is a no-op once a Play() invocation has already finished and cleared its
// own activeDone/stopSignal — it must not wait on stale state from a
// completed invocation.
func TestWaitStoppedNoActiveInvocationReturnsImmediately(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	// Run a trivial invocation (immediate EOF, no TTS) to completion.
	data := &LoadResult{ffmpegOut: io.NopCloser(bytes.NewReader(nil)), VideoID: "v", Title: "t", Duration: time.Second}
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 4)}
	if err := p.Play(context.Background(), data, vc); err != nil {
		t.Fatalf("Play: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := p.WaitStopped(ctx); err != nil {
		t.Fatalf("WaitStopped after a completed invocation = %v, want nil (should not wait on stale state)", err)
	}
}

// TestWaitStoppedTracksCurrentInvocation verifies WaitStopped blocks for the
// currently running invocation (not a prior, already-finished one) and
// returns only once that invocation has actually released the play mutex —
// the "stale canceled invocation" case: a second invocation's wait must not
// be satisfied by the first invocation's already-closed done channel.
func TestWaitStoppedTracksCurrentInvocation(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	// Invocation A: finishes immediately and clears activeDone/stopSignal.
	dataA := &LoadResult{ffmpegOut: io.NopCloser(bytes.NewReader(nil)), VideoID: "a", Title: "a", Duration: time.Second}
	vcA := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 4)}
	if err := p.Play(context.Background(), dataA, vcA); err != nil {
		t.Fatalf("Play A: %v", err)
	}

	// Invocation B: a long-running stream that only ends via Stop().
	dataB := &LoadResult{ffmpegOut: fakeInfiniteReader{}, VideoID: "b", Title: "b", Duration: time.Hour}
	vcB := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 256)}
	go func() {
		for range vcB.OpusSend {
			// drain so B's sends never block
		}
	}()
	playBDone := make(chan struct{})
	go func() {
		_ = p.Play(context.Background(), dataB, vcB)
		close(playBDone)
	}()

	// Give B a moment to actually start (acquire the mutex, set activeDone/stopSignal).
	time.Sleep(100 * time.Millisecond)

	// WaitStopped must NOT return early just because invocation A already
	// finished — B is still running.
	shortCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := p.WaitStopped(shortCtx); err == nil {
		t.Fatal("WaitStopped returned nil while invocation B was still active — " +
			"it is tracking a stale, already-finished invocation")
	}

	// Now let B finish and confirm WaitStopped correctly reports completion.
	p.Stop()
	waitErr := make(chan error, 1)
	go func() { waitErr <- p.WaitStopped(context.Background()) }()

	select {
	case err := <-waitErr:
		if err != nil {
			t.Fatalf("WaitStopped after Stop() = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WaitStopped never returned after Stop() — invocation B's fade-out/exit likely hung")
	}

	select {
	case <-playBDone:
	case <-time.After(time.Second):
		t.Fatal("Play() for invocation B did not return after WaitStopped reported completion")
	}
}

// --- waitForOpusDrain regression tests ---
//
// The voice sender fork buffers up to 100 frames; signaling PlaybackCompleted
// (which turns Discord speaking off) before those buffered frames actually
// go out would clip the end of the song. waitForOpusDrain closes that gap,
// but must still be bounded and cancelable so a stuck sender can't hang
// Play() forever.

// TestWaitForOpusDrainWaitsForQueueToEmpty verifies it blocks while frames
// are still buffered and returns true only once the queue is actually empty.
func TestWaitForOpusDrainWaitsForQueueToEmpty(t *testing.T) {
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 4)}
	vc.OpusSend <- []byte{0x01}
	vc.OpusSend <- []byte{0x02}

	result := make(chan bool, 1)
	start := time.Now()
	go func() {
		result <- waitForOpusDrain(context.Background(), nil, vc)
	}()

	const drainAfter = 80 * time.Millisecond
	time.Sleep(drainAfter)
	<-vc.OpusSend
	<-vc.OpusSend

	select {
	case ok := <-result:
		if !ok {
			t.Error("expected waitForOpusDrain to return true once the queue emptied")
		}
		if elapsed := time.Since(start); elapsed < drainAfter {
			t.Errorf("waitForOpusDrain returned after %v, before the queue was drained at %v — "+
				"it is not actually waiting for the buffered frames to go out", elapsed, drainAfter)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waitForOpusDrain did not return after the queue emptied")
	}
}

// TestWaitForOpusDrainReturnsFalseOnStop verifies a closed stop channel
// cancels the wait promptly instead of running out the 4-second deadline.
func TestWaitForOpusDrainReturnsFalseOnStop(t *testing.T) {
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}
	vc.OpusSend <- []byte{0x01} // never drained

	stop := make(chan struct{})
	result := make(chan bool, 1)
	start := time.Now()
	go func() {
		result <- waitForOpusDrain(context.Background(), stop, vc)
	}()

	time.Sleep(50 * time.Millisecond)
	close(stop)

	select {
	case ok := <-result:
		if ok {
			t.Error("expected waitForOpusDrain to report false once stop is closed")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("waitForOpusDrain took %v to react to stop — expected it to beat the 4s deadline", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waitForOpusDrain ignored its stop channel")
	}
}

// TestWaitForOpusDrainReturnsFalseOnContextCancel verifies ctx cancellation
// cancels the wait promptly, independent of the stop channel.
func TestWaitForOpusDrainReturnsFalseOnContextCancel(t *testing.T) {
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}
	vc.OpusSend <- []byte{0x01} // never drained

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan bool, 1)
	start := time.Now()
	go func() {
		result <- waitForOpusDrain(ctx, nil, vc)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case ok := <-result:
		if ok {
			t.Error("expected waitForOpusDrain to report false once ctx is canceled")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("waitForOpusDrain took %v to react to context cancellation — expected it to beat the 4s deadline", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waitForOpusDrain ignored context cancellation")
	}
}

// --- Stop/fade and PlaybackVoiceFailure regression tests ---
//
// Reviewer-flagged issues on the recovery fix: (1) Stop() closing
// Player.stopSignal raced with an in-flight send on a healthy, draining
// OpusSend — the pending frame could lose the race to the already-closed
// stop channel and the 5-frame fade-out got cut short, abandoning the pop
// suppression it exists for. (2) a genuinely dead sender during normal
// playback, the transition, or the final drain needs a distinct,
// recoverable failure signal (PlaybackVoiceFailure) that recovery can act
// on — but it must never fire for a deliberate Stop() or context
// cancellation, since those are not failures.

// TestStopPreservesFullFadeOnDrainingChannel verifies that Stop() on a
// channel that is being actively drained (just slowly, not dead) still
// results in the complete 5-frame fade-out being sent, not an early abort.
func TestStopPreservesFullFadeOnDrainingChannel(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}
	var stopped atomic.Bool
	var mu sync.Mutex
	var framesAfterStop int
	drainStop := make(chan struct{})
	go func() {
		for {
			select {
			case <-vc.OpusSend:
				// Throttle so sends routinely need the slow path in
				// safeSendOpusStop — the exact condition under which a
				// closed stop channel could previously win the race.
				time.Sleep(30 * time.Millisecond)
				if stopped.Load() {
					mu.Lock()
					framesAfterStop++
					mu.Unlock()
				}
			case <-drainStop:
				return
			}
		}
	}()
	defer close(drainStop)

	data := &LoadResult{ffmpegOut: fakeInfiniteReader{}, VideoID: "v", Title: "t", Duration: time.Hour}
	done := make(chan error, 1)
	go func() {
		done <- p.Play(context.Background(), data, vc)
	}()

	time.Sleep(100 * time.Millisecond) // let playback get going on a healthy channel
	stopped.Store(true)
	p.Stop()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Play() returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Play() did not return after Stop() on a draining channel")
	}

	mu.Lock()
	got := framesAfterStop
	mu.Unlock()
	if got < 5 {
		t.Fatalf("only %d frame(s) delivered after Stop() on a draining channel, want >= 5 (the full fade-out)", got)
	}
}

// TestPlaybackVoiceFailureOnDeadChannelDuringNormalSend verifies a dead
// (full, never-drained, no Stop()/cancel) channel during ordinary playback
// produces a PlaybackVoiceFailure notification carrying the right epoch and
// video ID — not a PlaybackStopped, and not nothing.
func TestPlaybackVoiceFailureOnDeadChannelDuringNormalSend(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}
	vc.OpusSend <- []byte{0xff} // fill it; nothing ever drains it

	data := &LoadResult{ffmpegOut: fakeInfiniteReader{}, VideoID: "dead-video", Title: "t", Duration: time.Hour}
	const epoch uint64 = 9
	done := make(chan error, 1)
	go func() {
		done <- p.PlayWithEpoch(context.Background(), data, vc, epoch)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("PlayWithEpoch returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("PlayWithEpoch did not return on a dead channel")
	}

	var failure *PlaybackNotification
	var extra []PlaybackNotification
	for {
		select {
		case notif := <-p.Notifications:
			if notif.Event == PlaybackStarted {
				continue // emitted before the dead send is ever attempted
			}
			if failure == nil {
				n := notif
				failure = &n
				continue
			}
			extra = append(extra, notif)
		default:
			goto checked
		}
	}
checked:
	if failure == nil {
		t.Fatal("expected a PlaybackVoiceFailure notification on a dead channel, got none")
	}
	if failure.Event != PlaybackVoiceFailure {
		t.Fatalf("notification = %q, want %q", failure.Event, PlaybackVoiceFailure)
	}
	if failure.PlaybackEpoch != epoch {
		t.Errorf("PlaybackEpoch = %d, want %d", failure.PlaybackEpoch, epoch)
	}
	if failure.VideoID == nil || *failure.VideoID != "dead-video" {
		t.Errorf("VideoID = %v, want %q", failure.VideoID, "dead-video")
	}
	// A dead channel must not also report PlaybackStopped (or anything else).
	if len(extra) != 0 {
		t.Fatalf("unexpected extra notification(s) after the failure: %+v", extra)
	}
}

// TestPlaybackVoiceFailureOnDeadDrainAtEOF verifies the EOF-stage path
// specifically: a channel that is healthy enough to accept the song's music
// frames (buffered, so the regular sends succeed) but is never drained
// still produces a PlaybackVoiceFailure once waitForOpusDrain's bound
// expires at end-of-stream — the EOF/transition/drain stage has its own
// failure path distinct from a mid-song send failure.
func TestPlaybackVoiceFailureOnDeadDrainAtEOF(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	const musicFrames = 2
	rawPCM := toneStereoPCM(musicFrames*960, eofTestMusicAmplitude, eofTestMusicFreqHz)
	data := &LoadResult{ffmpegOut: io.NopCloser(bytes.NewReader(rawPCM)), VideoID: "drain-dead-video", Title: "t", Duration: time.Hour}
	// Big enough to accept both music frames without blocking; nothing ever
	// drains it, so waitForOpusDrain's len(OpusSend)==0 check never passes.
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, musicFrames+2)}

	const epoch uint64 = 11
	done := make(chan error, 1)
	go func() {
		done <- p.PlayWithEpoch(context.Background(), data, vc, epoch)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("PlayWithEpoch returned error: %v", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("PlayWithEpoch did not return after a dead drain at EOF")
	}

	var failure *PlaybackNotification
	var extra []PlaybackNotification
	for {
		select {
		case notif := <-p.Notifications:
			if notif.Event == PlaybackStarted {
				continue
			}
			if failure == nil {
				n := notif
				failure = &n
				continue
			}
			extra = append(extra, notif)
		default:
			goto checked
		}
	}
checked:
	if failure == nil {
		t.Fatal("expected a PlaybackVoiceFailure notification from a dead drain at EOF, got none")
	}
	if failure.Event != PlaybackVoiceFailure {
		t.Fatalf("notification = %q, want %q", failure.Event, PlaybackVoiceFailure)
	}
	if failure.PlaybackEpoch != epoch {
		t.Errorf("PlaybackEpoch = %d, want %d", failure.PlaybackEpoch, epoch)
	}
	if failure.VideoID == nil || *failure.VideoID != "drain-dead-video" {
		t.Errorf("VideoID = %v, want %q", failure.VideoID, "drain-dead-video")
	}
	// Must not also report PlaybackCompleted — the drain never actually finished.
	if len(extra) != 0 {
		t.Fatalf("unexpected extra notification(s): %+v", extra)
	}
}

// TestFadeOutDeadSenderFailsOnFirstTimeoutNotFive verifies a dead OpusSend
// during the 5-frame fade-out returns (and emits PlaybackVoiceFailure)
// after the first ~2s send timeout, rather than retrying all 5 fade frames
// and taking up to 5x as long to notice the sender is gone.
func TestFadeOutDeadSenderFailsOnFirstTimeoutNotFive(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}
	vc.OpusSend <- []byte{0xff} // full; nothing ever drains it — dead from the start

	data := &LoadResult{ffmpegOut: fakeInfiniteReader{}, VideoID: "v", Title: "t", Duration: time.Hour}
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		done <- p.Play(context.Background(), data, vc)
	}()

	// Give the first (pre-fade) send a moment to actually hit the dead
	// channel and have Stop() land squarely inside that blocked send, so
	// the loop transitions into fade-out and immediately hits another dead
	// send on frame 1 of 5.
	time.Sleep(100 * time.Millisecond)
	p.Stop()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Play() returned error: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("Play() did not return — a dead sender during fade-out is retrying all 5 frames instead of failing fast")
	}

	elapsed := time.Since(start)
	// One ~2s send timeout (plus the fixed 50ms priming delay and slack),
	// not five: five would be >= 10s.
	if elapsed > 4*time.Second {
		t.Fatalf("Play() took %v to exit after Stop() on a dead sender during fade — "+
			"expected it to fail on the first ~2s timeout, not retry all 5 fade frames", elapsed)
	}
}

// TestNoVoiceFailureOnDeliberateStop verifies that Stop() on a healthy,
// draining channel produces no PlaybackVoiceFailure at all — Stop() is
// intentional, not a failure recovery should react to.
func TestNoVoiceFailureOnDeliberateStop(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 8)}
	drainStop := make(chan struct{})
	go func() {
		for {
			select {
			case <-vc.OpusSend:
			case <-drainStop:
				return
			}
		}
	}()
	defer close(drainStop)

	data := &LoadResult{ffmpegOut: fakeInfiniteReader{}, VideoID: "v", Title: "t", Duration: time.Hour}
	done := make(chan error, 1)
	go func() {
		done <- p.Play(context.Background(), data, vc)
	}()

	time.Sleep(100 * time.Millisecond)
	p.Stop()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Play() returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Play() did not return after Stop()")
	}

	close(p.Notifications)
	for notif := range p.Notifications {
		if notif.Event == PlaybackVoiceFailure {
			t.Fatalf("deliberate Stop() produced a PlaybackVoiceFailure notification: %+v", notif)
		}
	}
}

// TestNoVoiceFailureOnContextCancellation verifies that a canceled context
// on an otherwise-dead channel also produces no PlaybackVoiceFailure —
// cancellation is the caller rescinding playback, not a transport failure.
func TestNoVoiceFailureOnContextCancellation(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}
	vc.OpusSend <- []byte{0xff} // dead: full and never drained

	ctx, cancel := context.WithCancel(context.Background())
	data := &LoadResult{ffmpegOut: fakeInfiniteReader{}, VideoID: "v", Title: "t", Duration: time.Hour}
	done := make(chan error, 1)
	go func() {
		done <- p.Play(ctx, data, vc)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Play() did not return after context cancellation")
	}

	close(p.Notifications)
	for notif := range p.Notifications {
		if notif.Event == PlaybackVoiceFailure {
			t.Fatalf("context cancellation produced a PlaybackVoiceFailure notification: %+v", notif)
		}
	}
}

// --- EOF / transition-speech ordering regression tests ---
//
// Incident follow-up: transition speech moved to play strictly after the
// final music frame (it previously pre-empted the song's last ~5 frames via
// a timed crossfade window, cutting the ending short and fading it out).
// These tests exercise the real Play() loop end-to-end — a fake ffmpegOut
// PCM source feeding a real VoiceConnection.OpusSend channel — and verify
// observable audio behavior via actual Opus encode/decode, rather than
// asserting on Play()'s internal control flow.

type fakeTTSConsumer struct {
	tts *TTSPlayback
}

func (f *fakeTTSConsumer) ConsumeTTS() *TTSPlayback {
	t := f.tts
	f.tts = nil
	return t
}

func (f *fakeTTSConsumer) HasTTS() bool {
	return f.tts != nil
}

const (
	eofTestMusicAmplitude   = 3000.0
	eofTestMusicFreqHz      = 300.0
	eofTestTransitionRawAmp = 3000.0 // pre-boost; amplifySamples applies ttsVolumeBoost (4x)
)

// toneStereoPCM renders nMono mono sine samples as little-endian stereo PCM
// (L==R), suitable for feeding directly into Player's ffmpegOut reader.
func toneStereoPCM(nMono int, amplitude, freqHz float64) []byte {
	const sampleRate = 48000
	samples := make([]int16, nMono*2)
	for i := 0; i < nMono; i++ {
		v := int16(amplitude * math.Sin(2*math.Pi*freqHz*float64(i)/sampleRate))
		samples[i*2] = v
		samples[i*2+1] = v
	}
	buf := new(bytes.Buffer)
	if err := binary.Write(buf, binary.LittleEndian, samples); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// peakAbsAmplitude decodes an Opus frame and returns the peak absolute
// sample value — used to tell "has an audible signal" from "near silence".
func peakAbsAmplitude(t *testing.T, dec *opus.Decoder, frame []byte) int {
	t.Helper()
	pcm := make([]int16, 960*2)
	n, err := dec.Decode(frame, pcm)
	if err != nil {
		t.Fatalf("opus decode failed: %v", err)
	}
	peak := 0
	for _, s := range pcm[:n*2] {
		v := int(s)
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
	}
	return peak
}

// newCapturingVoiceConnection returns a VoiceConnection whose OpusSend is
// continuously drained in the background, exactly as the real voice sender
// would, recording every frame in arrival order. Play() now waits
// (waitForOpusDrain) for OpusSend to empty before signaling completion, so
// tests must drain concurrently instead of inspecting the channel only
// after Play() returns. Call the returned stop function after Play() has
// returned to get the captured frames.
func newCapturingVoiceConnection(bufferCap int) (*discordgo.VoiceConnection, func() [][]byte) {
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, bufferCap)}
	var mu sync.Mutex
	var frames [][]byte
	stopDrain := make(chan struct{})
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			select {
			case f := <-vc.OpusSend:
				mu.Lock()
				frames = append(frames, f)
				mu.Unlock()
			case <-stopDrain:
				// Flush anything already buffered before exiting; the caller
				// only calls this after Play() has returned, so no further
				// sends can race in.
				for {
					select {
					case f := <-vc.OpusSend:
						mu.Lock()
						frames = append(frames, f)
						mu.Unlock()
					default:
						return
					}
				}
			}
		}
	}()
	return vc, func() [][]byte {
		close(stopDrain)
		<-drainDone
		mu.Lock()
		defer mu.Unlock()
		return append([][]byte(nil), frames...)
	}
}

func runPlayToCompletion(t *testing.T, p *Player, rawPCM []byte, vc *discordgo.VoiceConnection) {
	t.Helper()
	data := &LoadResult{
		ffmpegOut: io.NopCloser(bytes.NewReader(rawPCM)),
		VideoID:   "regression-video",
		Title:     "regression-title",
		Duration:  time.Hour, // long enough that no stale duration-based trigger could fire
	}
	done := make(chan error, 1)
	go func() {
		done <- p.Play(context.Background(), data, vc)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Play() returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Play() did not return — EOF/transition/drain path likely hung")
	}
}

// TestPlayAppendsTransitionAfterAllMusicFrames verifies that, on a clean
// end-of-stream with a pending transition, every music frame is sent at full
// volume (no fade) before the transition frame — and that the transition is
// genuinely appended, not substituted for the tail of the song.
func TestPlayAppendsTransitionAfterAllMusicFrames(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	const musicFrames = 4
	rawPCM := toneStereoPCM(musicFrames*960, eofTestMusicAmplitude, eofTestMusicFreqHz)

	ttsSamples := make([]int16, 960*2)
	for i := 0; i < 960; i++ {
		v := int16(eofTestTransitionRawAmp * math.Sin(2*math.Pi*eofTestMusicFreqHz*float64(i)/48000))
		ttsSamples[i*2] = v
		ttsSamples[i*2+1] = v
	}
	p.SetTTSConsumer(&fakeTTSConsumer{tts: &TTSPlayback{Samples: ttsSamples}})

	vc, collect := newCapturingVoiceConnection(musicFrames + 2)
	runPlayToCompletion(t, p, rawPCM, vc)

	frames := collect()
	if len(frames) != musicFrames+1 {
		t.Fatalf("got %d opus frames, want %d music + 1 transition", len(frames), musicFrames+1)
	}

	dec, err := opus.NewDecoder(48000, 2)
	if err != nil {
		t.Fatalf("opus.NewDecoder: %v", err)
	}

	firstMusicPeak := peakAbsAmplitude(t, dec, frames[0])
	lastMusicPeak := peakAbsAmplitude(t, dec, frames[musicFrames-1])
	transitionPeak := peakAbsAmplitude(t, dec, frames[musicFrames])

	if firstMusicPeak < 500 {
		t.Fatalf("first music frame peak = %d, expected an audible tone", firstMusicPeak)
	}
	// The regression this guards: transition speech used to pre-empt a timed
	// crossfade window that faded the last 5 music frames down to ~0.4% of
	// their amplitude. A clean EOF with no Stop()/Pause() in play must leave
	// the final music frame at essentially full amplitude.
	if ratio := float64(lastMusicPeak) / float64(firstMusicPeak); ratio < 0.5 {
		t.Fatalf("last music frame peak = %d (%.0f%% of first frame's %d) — song ending was faded/cut",
			lastMusicPeak, ratio*100, firstMusicPeak)
	}
	// The transition is boosted 4x relative to the music; it must be clearly
	// louder than the music it follows, and it must come after all of it.
	if transitionPeak < 2*lastMusicPeak {
		t.Fatalf("transition frame peak = %d, want clearly louder than preceding music peak %d",
			transitionPeak, lastMusicPeak)
	}
}

// TestPlayEncodesPartialFinalFrameBeforeTransition verifies that a trailing
// partial PCM frame (ffmpeg output that doesn't land on a clean 20ms
// boundary) is zero-padded and encoded as real audio — not silently dropped
// — and that the transition still only plays after it.
func TestPlayEncodesPartialFinalFrameBeforeTransition(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	const fullFrames = 2
	const partialMonoSamples = 480 // half a 960-sample (20ms) frame
	rawPCM := append(
		toneStereoPCM(fullFrames*960, eofTestMusicAmplitude, eofTestMusicFreqHz),
		toneStereoPCM(partialMonoSamples, eofTestMusicAmplitude, eofTestMusicFreqHz)...,
	)

	ttsSamples := make([]int16, 960*2)
	for i := range ttsSamples {
		ttsSamples[i] = int16(eofTestTransitionRawAmp)
	}
	p.SetTTSConsumer(&fakeTTSConsumer{tts: &TTSPlayback{Samples: ttsSamples}})

	vc, collect := newCapturingVoiceConnection(fullFrames + 2)
	runPlayToCompletion(t, p, rawPCM, vc)

	frames := collect()
	// fullFrames full music frames + 1 zero-padded partial frame + 1 transition.
	if len(frames) != fullFrames+2 {
		t.Fatalf("got %d opus frames, want %d (full music + partial + transition)", len(frames), fullFrames+2)
	}

	dec, err := opus.NewDecoder(48000, 2)
	if err != nil {
		t.Fatalf("opus.NewDecoder: %v", err)
	}

	partialFramePeak := peakAbsAmplitude(t, dec, frames[fullFrames])
	if partialFramePeak < 500 {
		t.Fatalf("partial final frame peak = %d — the song's trailing partial frame was dropped "+
			"instead of being zero-padded and sent", partialFramePeak)
	}

	transitionPeak := peakAbsAmplitude(t, dec, frames[fullFrames+1])
	if transitionPeak < 2*partialFramePeak {
		t.Fatalf("transition frame peak = %d, want clearly louder than the partial music frame's %d",
			transitionPeak, partialFramePeak)
	}
}

// TestPlayWithEpochStampsNotifications verifies every notification emitted
// by a PlayWithEpoch invocation carries that invocation's epoch. Controllers
// use this to discard notifications from a superseded (stale) invocation
// instead of acting on them as if they came from the current one.
func TestPlayWithEpochStampsNotifications(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	rawPCM := toneStereoPCM(960, eofTestMusicAmplitude, eofTestMusicFreqHz) // one frame, then EOF
	data := &LoadResult{ffmpegOut: io.NopCloser(bytes.NewReader(rawPCM)), VideoID: "v", Title: "t", Duration: time.Second}
	vc, collect := newCapturingVoiceConnection(4)

	const wantEpoch uint64 = 42
	done := make(chan error, 1)
	go func() { done <- p.PlayWithEpoch(context.Background(), data, vc, wantEpoch) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("PlayWithEpoch: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("PlayWithEpoch did not return — EOF/drain path likely hung")
	}
	collect()

	close(p.Notifications)
	var count int
	for notif := range p.Notifications {
		count++
		if notif.PlaybackEpoch != wantEpoch {
			t.Errorf("notification %q has PlaybackEpoch=%d, want %d", notif.Event, notif.PlaybackEpoch, wantEpoch)
		}
	}
	if count == 0 {
		t.Fatal("expected at least one notification (PlaybackStarted/PlaybackCompleted)")
	}
}
