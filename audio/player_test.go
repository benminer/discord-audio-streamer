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

// --- Pause / speaking-indicator regression tests ---
//
// Incident: pausing leaves Discord's green speaking indicator lit. The pause
// loop keeps encoding and sending a silence frame every 20ms for as long as
// the song stays paused — from Discord's perspective the bot never stops
// talking, so the indicator never turns off. These tests pin the contract a
// fix must satisfy: no continuous Opus traffic while paused, the song
// position stays exactly where it was left, resuming actually resumes, and
// Stop()/context-cancel while paused still unblocks Play() promptly.

// pacedInfiniteReader streams full-size silent frames forever like
// fakeInfiniteReader, but paces each read to roughly one 20ms frame
// interval — matching how a real ffmpeg pipe delivers audio in real time.
// Without this, Play()'s main (unpaused) send loop has no built-in pacing
// of its own and will produce frames as fast as the CPU allows, which races
// arbitrarily far ahead of wall-clock test assertions about "before" and
// "after" pause. Each instance counts its own reads (reads is always
// non-nil, created fresh per test) so a goroutine orphaned by one test
// under heavy load can never pollute another test's read count.
type pacedInfiniteReader struct {
	reads *atomic.Int64
}

func (r pacedInfiniteReader) Read(p []byte) (int, error) {
	r.reads.Add(1)
	time.Sleep(15 * time.Millisecond)
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func (pacedInfiniteReader) Close() error { return nil }

// pauseTestLoadResult builds a LoadResult over an endless silent PCM stream
// so Play() keeps running until the test stops it — standing in for a song
// that is still mid-playback when Pause() is called. The returned counter
// tracks reads from this specific LoadResult's stream only.
func pauseTestLoadResult() (*LoadResult, *atomic.Int64) {
	reads := &atomic.Int64{}
	return &LoadResult{ffmpegOut: pacedInfiniteReader{reads: reads}, VideoID: "pause-test-video", Title: "t", Duration: time.Hour}, reads
}

// drainNotification waits for the given notification type, discarding any
// earlier ones (e.g. PlaybackStarted) ahead of it — so Pause()/Resume()'s
// synchronous send to Player.Notifications can never block the test, and
// callers don't need to know exactly what else is already queued.
func drainNotification(t *testing.T, p *Player, want PlaybackNotificationType) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case notif := <-p.Notifications:
			if notif.Event == want {
				return
			}
		case <-deadline:
			t.Fatalf("expected a %q notification, got none", want)
		}
	}
}

// startPausablePlay starts Play() over an endless stream and returns its
// capturing voice connection, a function to collect frame-arrival
// timestamps so far, a counter of reads from the underlying song stream,
// and a cleanup that stops playback and waits for Play() to return.
func startPausablePlay(t *testing.T, p *Player) (vc *discordgo.VoiceConnection, timestampsSoFar func() []time.Time, reads *atomic.Int64, cleanup func()) {
	t.Helper()
	vc = &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1000)}
	var mu sync.Mutex
	var timestamps []time.Time
	drainStop := make(chan struct{})
	go func() {
		for {
			select {
			case <-vc.OpusSend:
				mu.Lock()
				timestamps = append(timestamps, time.Now())
				mu.Unlock()
			case <-drainStop:
				return
			}
		}
	}()

	data, reads := pauseTestLoadResult()
	done := make(chan error, 1)
	go func() {
		done <- p.Play(context.Background(), data, vc)
	}()

	timestampsSoFar = func() []time.Time {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Time(nil), timestamps...)
	}
	cleanup = func() {
		p.Stop()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("Play() did not return during test cleanup")
		}
		close(drainStop)
	}
	return vc, timestampsSoFar, reads, cleanup
}

// TestPauseStopsContinuousOpusFrames verifies that once paused (and any
// brief, intentional wind-down fade has finished), the player stops sending
// opus frames entirely — including silence. A handful of fade-out frames at
// the moment Pause() is called is fine; a frame every ~20ms for the whole
// pause window is exactly the bug (it keeps Discord's speaking indicator lit,
// since Discord's sender marks speaking=true for every packet it forwards,
// silence included).
func TestPauseStopsContinuousOpusFrames(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	_, timestampsSoFar, _, cleanup := startPausablePlay(t, p)
	defer cleanup()

	time.Sleep(150 * time.Millisecond) // steady, unpaused playback
	if len(timestampsSoFar()) == 0 {
		t.Fatal("no frames observed before pause — test setup problem")
	}

	p.Pause(context.Background())
	drainNotification(t, p, PlaybackPaused) // only sent once the loop has actually settled into paused

	settledAt := time.Now()
	framesAtSettle := len(timestampsSoFar())

	time.Sleep(400 * time.Millisecond) // far longer than the brief wind-down fade

	var framesAfterSettle int
	for _, ts := range timestampsSoFar()[framesAtSettle:] {
		if ts.After(settledAt) {
			framesAfterSettle++
		}
	}
	if framesAfterSettle != 0 {
		t.Fatalf("got %d opus frame(s) sent after pause had fully settled (PlaybackPaused was already observed), want 0 — "+
			"a continuous stream of frames while paused is what keeps Discord's speaking indicator lit", framesAfterSettle)
	}
}

// TestPausePreservesPosition verifies the song position does not move at
// all while paused — the user should resume exactly where they left off,
// never losing or skipping audio.
func TestPausePreservesPosition(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	_, _, _, cleanup := startPausablePlay(t, p)
	defer cleanup()

	time.Sleep(150 * time.Millisecond)
	p.Pause(context.Background())
	drainNotification(t, p, PlaybackPaused)

	posFirst := p.GetPosition()
	time.Sleep(300 * time.Millisecond)
	posSecond := p.GetPosition()

	if posFirst != posSecond {
		t.Fatalf("position moved while paused: %v -> %v, want unchanged", posFirst, posSecond)
	}
}

// TestResumeContinuesPlayback verifies that Resume() actually resumes: the
// position advances again and opus frames flow again, picking up from
// where the song was paused rather than staying frozen or restarting.
func TestResumeContinuesPlayback(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	_, timestampsSoFar, _, cleanup := startPausablePlay(t, p)
	defer cleanup()

	time.Sleep(150 * time.Millisecond)
	p.Pause(context.Background())
	drainNotification(t, p, PlaybackPaused)

	posWhilePaused := p.GetPosition()
	time.Sleep(200 * time.Millisecond)
	if got := p.GetPosition(); got != posWhilePaused {
		t.Fatalf("position moved before Resume() was even called: %v -> %v", posWhilePaused, got)
	}

	resumeStart := time.Now()
	p.Resume(context.Background())
	drainNotification(t, p, PlaybackResumed)

	time.Sleep(150 * time.Millisecond)

	if got := p.GetPosition(); got <= posWhilePaused {
		t.Fatalf("position did not advance after Resume(): %v -> %v", posWhilePaused, got)
	}

	var framesAfterResume int
	for _, ts := range timestampsSoFar() {
		if ts.After(resumeStart) {
			framesAfterResume++
		}
	}
	if framesAfterResume == 0 {
		t.Fatal("no opus frames were sent after Resume() — playback did not actually continue")
	}
}

// TestStopUnblocksWhilePaused verifies that Stop() called while the player
// is paused still makes Play() return promptly, instead of hanging forever
// in the paused loop.
func TestStopUnblocksWhilePaused(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1000)}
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

	data, _ := pauseTestLoadResult()
	done := make(chan error, 1)
	go func() {
		done <- p.Play(context.Background(), data, vc)
	}()

	time.Sleep(100 * time.Millisecond)
	p.Pause(context.Background())
	drainNotification(t, p, PlaybackPaused)
	time.Sleep(150 * time.Millisecond) // settle well past any wind-down fade, genuinely paused

	p.Stop()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Play() returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Play() did not return after Stop() while paused")
	}
}

// TestContextCancelUnblocksWhilePaused verifies that canceling the
// invocation's context while paused also makes Play() return promptly,
// independent of Stop().
func TestContextCancelUnblocksWhilePaused(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1000)}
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

	ctx, cancel := context.WithCancel(context.Background())
	data, _ := pauseTestLoadResult()
	done := make(chan error, 1)
	go func() {
		done <- p.Play(ctx, data, vc)
	}()

	time.Sleep(100 * time.Millisecond)
	p.Pause(context.Background())
	drainNotification(t, p, PlaybackPaused)
	time.Sleep(150 * time.Millisecond)

	cancel()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Play() did not return after context cancellation while paused")
	}
}

// drainAllPending discards every notification currently queued, without
// blocking once the channel is empty.
func drainAllPending(p *Player) {
	for {
		select {
		case <-p.Notifications:
		default:
			return
		}
	}
}

// waitForCommandsSettled polls until a burst of queued Pause()/Resume()
// commands has actually been drained by the Play() loop, and any resulting
// wind-down fade has fully completed. Checking fadeOutRemaining alone is
// not enough: right after enqueuing a burst, fadeOutRemaining can still
// read 0 simply because the loop hasn't processed the queue yet, which
// lets a settlement check race ahead of the queue and pass for the wrong
// reason. Waiting for the queue to empty first removes that ambiguity.
func waitForCommandsSettled(t *testing.T, p *Player) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		p.activeMu.Lock()
		commands := p.activeCommands
		pending := commands != nil && len(commands) > 0
		p.activeMu.Unlock()
		if !pending {
			break
		}
		select {
		case <-deadline:
			t.Fatal("queued pause/resume commands never drained")
		case <-ticker.C:
		}
	}
	for p.fadeOutRemaining.Load() != 0 {
		select {
		case <-deadline:
			t.Fatal("fade-out never settled back to 0")
		case <-ticker.C:
		}
	}
}

// TestDoublePauseIsIdempotent verifies that calling Pause() again while
// already paused is a no-op: no extra fade-out, no extra reads from the
// song buffer, no extra opus frames, and no duplicate PlaybackPaused
// notification. A rearmed fade on a redundant Pause() could briefly turn
// Discord's speaking indicator back on just as the first fix stopped it.
func TestDoublePauseIsIdempotent(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	_, timestampsSoFar, reads, cleanup := startPausablePlay(t, p)
	defer cleanup()

	time.Sleep(150 * time.Millisecond)
	p.Pause(context.Background())
	drainNotification(t, p, PlaybackPaused)
	time.Sleep(150 * time.Millisecond) // let the fade fully settle into steady paused state

	framesBefore := len(timestampsSoFar())
	readsBefore := reads.Load()

	p.Pause(context.Background()) // redundant — must be a no-op

	select {
	case notif := <-p.Notifications:
		t.Fatalf("a redundant Pause() produced an unexpected notification: %+v", notif)
	case <-time.After(300 * time.Millisecond):
	}

	if got := len(timestampsSoFar()); got != framesBefore {
		t.Fatalf("a redundant Pause() sent %d additional opus frame(s), want 0", got-framesBefore)
	}
	if got := reads.Load(); got != readsBefore {
		t.Fatalf("a redundant Pause() triggered %d additional song read(s) (it rearmed the fade-out), want 0", got-readsBefore)
	}
	if !p.IsPaused() {
		t.Fatal("player no longer reports paused after a redundant Pause() call")
	}
}

// TestRapidPauseResumeSettlesOnResume verifies that rapidly toggling
// Pause()/Resume() several times and ending on Resume() leaves playback in
// a consistent, un-stuck state: frames flow again once things settle.
func TestRapidPauseResumeSettlesOnResume(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	_, timestampsSoFar, _, cleanup := startPausablePlay(t, p)
	defer cleanup()

	time.Sleep(100 * time.Millisecond)
	for i := 0; i < 5; i++ {
		p.Pause(context.Background())
		p.Resume(context.Background())
	}
	waitForCommandsSettled(t, p) // net effect cancels any fade within the same drained batch
	drainAllPending(p)

	if p.IsPaused() {
		t.Fatal("player reports paused after rapid toggling that ended on Resume()")
	}

	settledAt := time.Now()
	time.Sleep(150 * time.Millisecond)

	var framesAfterSettle int
	for _, ts := range timestampsSoFar() {
		if ts.After(settledAt) {
			framesAfterSettle++
		}
	}
	if framesAfterSettle == 0 {
		t.Fatal("no opus frames flowed after rapid pause/resume toggling settled on Resume() — playback is stuck")
	}
}

// TestRapidPauseResumeSettlesOnPause verifies the opposite ordering: rapid
// toggling that ends on Pause() leaves playback consistently stopped, not
// stuck mid-transition still sending frames.
func TestRapidPauseResumeSettlesOnPause(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	_, timestampsSoFar, _, cleanup := startPausablePlay(t, p)
	defer cleanup()

	time.Sleep(100 * time.Millisecond)
	for i := 0; i < 5; i++ {
		p.Resume(context.Background())
		p.Pause(context.Background())
	}
	// The final Pause() runs a real wind-down fade before settling, and that
	// settlement always ends with a PlaybackPaused notification (the loop
	// announces it once the fade completes and the channel has drained).
	drainNotification(t, p, PlaybackPaused)
	drainAllPending(p)

	if !p.IsPaused() {
		t.Fatal("player does not report paused after rapid toggling that ended on Pause()")
	}

	settledAt := time.Now()
	time.Sleep(200 * time.Millisecond)

	var framesAfterSettle int
	for _, ts := range timestampsSoFar() {
		if ts.After(settledAt) {
			framesAfterSettle++
		}
	}
	if framesAfterSettle != 0 {
		t.Fatalf("got %d opus frame(s) after rapid pause/resume toggling settled on Pause(), want 0", framesAfterSettle)
	}
}

// TestPauseResumePauseEmitsOrderedNotifications verifies that a
// Pause -> Resume -> Pause sequence, issued with the second Pause() fired
// immediately after Resume() (no settling time in between, so Resume's own
// settlement may still be in flight when the next Pause is queued), still
// produces exactly Paused, then Resumed, then Paused, in that order, with
// no opus frames once the final Pause has fully settled.
func TestPauseResumePauseEmitsOrderedNotifications(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	_, timestampsSoFar, _, cleanup := startPausablePlay(t, p)
	defer cleanup()

	time.Sleep(100 * time.Millisecond)

	p.Pause(context.Background())
	drainNotification(t, p, PlaybackPaused)

	// Fired back-to-back, with no sleep between them: Resume's own
	// settlement (and notification) may still be in flight when Pause is
	// queued right behind it.
	p.Resume(context.Background())
	p.Pause(context.Background())

	// Order matters here, so read notifications directly rather than
	// using drainNotification's skip-ahead search.
	first := <-p.Notifications
	if first.Event != PlaybackResumed {
		t.Fatalf("notification 1 = %q, want %q", first.Event, PlaybackResumed)
	}
	second := <-p.Notifications
	if second.Event != PlaybackPaused {
		t.Fatalf("notification 2 = %q, want %q", second.Event, PlaybackPaused)
	}

	if !p.IsPaused() {
		t.Fatal("player does not report paused after the final Pause() settled")
	}

	settledAt := time.Now()
	time.Sleep(200 * time.Millisecond)

	var framesAfterSettle int
	for _, ts := range timestampsSoFar() {
		if ts.After(settledAt) {
			framesAfterSettle++
		}
	}
	if framesAfterSettle != 0 {
		t.Fatalf("got %d opus frame(s) after the final Pause() settled, want 0", framesAfterSettle)
	}
}

// TestPauseRejectedDuringAnnouncement verifies that Pause() is rejected
// (returns false, has no effect) while a standalone announcement is
// playing — announcements and transitions are not pausable, and silently
// accepting the command would leave Pause() looking like it worked while
// actually doing nothing.
func TestPauseRejectedDuringAnnouncement(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 100)}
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

	// 10 frames (200ms) of TTS audio — long enough that the announcement is
	// still in progress when the test calls Pause().
	ttsSamples := make([]int16, 960*2*10)
	tts := &TTSPlayback{Samples: ttsSamples}

	done := make(chan error, 1)
	go func() {
		done <- p.PlayAnnouncementWithEpoch(context.Background(), tts, vc, 0)
	}()

	time.Sleep(80 * time.Millisecond) // past the 50ms priming delay, into playTransition

	if accepted := p.Pause(context.Background()); accepted {
		t.Fatal("Pause() was accepted during an announcement, want rejected")
	}
	if p.IsPaused() {
		t.Fatal("player reports paused after a rejected Pause() call during an announcement")
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("PlayAnnouncementWithEpoch did not return")
	}
}

// TestStopWhilePausedPreservesFullFadeAndSilencesOnce verifies that Stop()
// called while paused still runs the complete 5-frame wind-down fade (not
// cut short just because the player was paused when Stop() landed), emits
// exactly one PlaybackSilenced once that fade completes (so the controller
// can turn Discord's speaking indicator off even though the fade itself
// had to resend audio), and never emits a PlaybackResumed — a stop that
// interrupts an announced pause is not a resume.
func TestStopWhilePausedPreservesFullFadeAndSilencesOnce(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1000)}
	var mu sync.Mutex
	var frameCount int
	drainStop := make(chan struct{})
	go func() {
		for {
			select {
			case <-vc.OpusSend:
				mu.Lock()
				frameCount++
				mu.Unlock()
			case <-drainStop:
				return
			}
		}
	}()
	defer close(drainStop)

	data, _ := pauseTestLoadResult()
	done := make(chan error, 1)
	go func() {
		done <- p.Play(context.Background(), data, vc)
	}()

	time.Sleep(150 * time.Millisecond)
	p.Pause(context.Background())
	drainNotification(t, p, PlaybackPaused)
	time.Sleep(100 * time.Millisecond) // genuinely steady paused, no frames flowing

	mu.Lock()
	framesBeforeStop := frameCount
	mu.Unlock()

	p.Stop()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Play() returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Play() did not return after Stop() while paused")
	}

	// Play() returning only means the frames were handed to vc.OpusSend; the
	// drain goroutine that counts them runs asynchronously, so give it a
	// moment to actually catch up before reading the final count.
	deadline := time.After(time.Second)
	var framesDuringStopFade int
	for {
		mu.Lock()
		framesDuringStopFade = frameCount - framesBeforeStop
		mu.Unlock()
		if framesDuringStopFade >= 5 {
			break
		}
		select {
		case <-deadline:
			goto doneWaiting
		case <-time.After(5 * time.Millisecond):
		}
	}
doneWaiting:
	if framesDuringStopFade != 5 {
		t.Fatalf("got %d opus frame(s) during the stop fade while paused, want exactly 5 (the full wind-down)", framesDuringStopFade)
	}

	close(p.Notifications)
	var events []PlaybackNotificationType
	for notif := range p.Notifications {
		events = append(events, notif.Event)
	}
	silencedCount := 0
	for _, e := range events {
		if e == PlaybackResumed {
			t.Fatalf("Stop() while paused emitted a PlaybackResumed, want none: %v", events)
		}
		if e == PlaybackSilenced {
			silencedCount++
		}
	}
	if silencedCount != 1 {
		t.Fatalf("got %d PlaybackSilenced notification(s) after Stop() while paused, want exactly 1: %v", silencedCount, events)
	}
	if len(events) == 0 || events[len(events)-1] != PlaybackSilenced {
		t.Fatalf("PlaybackSilenced was not the final notification after Stop() while paused: %v", events)
	}
}

// TestNotifyStopSilencedReturnsOnFullNotificationsBuffer verifies that
// notifyStopSilenced cannot wedge forever when the Notifications channel is
// already full — it must give up on its own ~250ms bound rather than
// blocking indefinitely on a stuck consumer.
func TestNotifyStopSilencedReturnsOnFullNotificationsBuffer(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	// Fill the Notifications buffer completely so the send inside
	// notifyStopSilenced can never succeed.
	for i := 0; i < cap(p.Notifications); i++ {
		p.Notifications <- PlaybackNotification{}
	}

	// An already-drained OpusSend so waitForOpusDrainAfterStop returns
	// immediately — this test is about the notification send bound, not
	// the drain wait.
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}

	start := time.Now()
	done := make(chan struct{})
	go func() {
		p.notifyStopSilenced(context.Background(), 1, "video", vc, true)
		close(done)
	}()

	select {
	case <-done:
		if elapsed := time.Since(start); elapsed > 900*time.Millisecond {
			t.Fatalf("notifyStopSilenced took %v with a full Notifications buffer — "+
				"want well under 1s given its own ~250ms bound", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("notifyStopSilenced wedged indefinitely on a full Notifications buffer")
	}
}

func TestRecoveryPositionRetainsSuccessfulSendAfterPlayerExitAndChecksIdentity(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	const start = 42 * time.Second
	data := &LoadResult{ffmpegOut: io.NopCloser(bytes.NewReader(toneStereoPCM(960, eofTestMusicAmplitude, eofTestMusicFreqHz))), VideoID: "song", Title: "song", Duration: 90 * time.Second, StartOffset: start}
	vc, collect := newCapturingVoiceConnection(4)
	const epoch uint64 = 77
	done := make(chan error, 1)
	go func() { done <- p.PlayWithEpoch(context.Background(), data, vc, epoch) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("PlayWithEpoch: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("PlayWithEpoch did not finish")
	}
	collect()

	position, ok := p.RecoveryPosition(epoch, p.recoveryInvocationID, "song")
	if !ok {
		t.Fatal("RecoveryPosition rejected the completed song invocation")
	}
	if position < start+20*time.Millisecond || position > start+40*time.Millisecond {
		t.Fatalf("send-queue position = %s, want start offset plus one successful 20ms frame", position)
	}
	if _, ok := p.RecoveryPosition(epoch-1, p.recoveryInvocationID, "song"); ok {
		t.Fatal("RecoveryPosition accepted stale epoch")
	}
	if _, ok := p.RecoveryPosition(epoch, p.recoveryInvocationID, "other-song"); ok {
		t.Fatal("RecoveryPosition accepted a different video")
	}
	if _, ok := p.RecoveryPosition(epoch, p.recoveryInvocationID+1, "song"); ok {
		t.Fatal("RecoveryPosition accepted a stale same-video invocation")
	}
}

func TestRecoveryPositionDoesNotAdvanceWhenFirstSendFails(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	const start = 42 * time.Second
	data := &LoadResult{ffmpegOut: io.NopCloser(bytes.NewReader(toneStereoPCM(960, eofTestMusicAmplitude, eofTestMusicFreqHz))), VideoID: "song", Title: "song", Duration: time.Minute, StartOffset: start}
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte)}
	close(vc.OpusSend)
	const epoch uint64 = 78
	done := make(chan error, 1)
	go func() { done <- p.PlayWithEpoch(context.Background(), data, vc, epoch) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("PlayWithEpoch did not exit after failed send")
	}
	position, ok := p.RecoveryPosition(epoch, p.recoveryInvocationID, "song")
	if !ok {
		t.Fatal("RecoveryPosition rejected failed song invocation")
	}
	if position != start {
		t.Fatalf("position = %s after failed send, want unchanged start offset %s", position, start)
	}
}

func TestAnnouncementDoesNotReplaceSongRecoveryInvocationWatermark(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	vc, collect := newCapturingVoiceConnection(32)
	const epoch uint64 = 88
	data := &LoadResult{ffmpegOut: io.NopCloser(bytes.NewReader(toneStereoPCM(960, eofTestMusicAmplitude, eofTestMusicFreqHz))), VideoID: "same-video", Title: "song", Duration: time.Minute}
	done := make(chan error, 1)
	go func() { done <- p.PlayWithEpoch(context.Background(), data, vc, epoch) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("PlayWithEpoch: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("song playback did not finish")
	}
	collect()
	var songInvocation uint64
	for {
		select {
		case event := <-p.Notifications:
			if event.Event == PlaybackStarted {
				songInvocation = event.PlaybackInvocationID
			}
		default:
			goto songEventsDrained
		}
	}
songEventsDrained:
	if songInvocation == 0 {
		t.Fatal("song invocation watermark missing")
	}
	before, ok := p.RecoveryPosition(epoch, songInvocation, "same-video")
	if !ok {
		t.Fatal("song recovery position unavailable before announcement")
	}

	// This fixture has no Discord voice websocket, so the announcement cannot
	// begin sending. The call still exercises the announcement invocation's
	// setup/cleanup path; it must not overwrite the saved song watermark.
	announcement := &TTSPlayback{Samples: make([]int16, 960*2)}
	if err := p.PlayAnnouncementWithEpoch(context.Background(), announcement, vc, epoch); err == nil {
		t.Fatal("expected the websocket-less fixture to reject announcement startup")
	}
	after, ok := p.RecoveryPosition(epoch, songInvocation, "same-video")
	if !ok {
		t.Fatal("announcement replaced the song invocation watermark")
	}
	if after != before {
		t.Fatalf("announcement changed song position from %s to %s", before, after)
	}
	if _, ok := p.RecoveryPosition(epoch, songInvocation+1, "same-video"); ok {
		t.Fatal("announcement watermark was accepted as a song invocation")
	}
}
