package audio

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// --- helpers ---

// requestTestVoice returns a fake voice connection whose OpusSend is drained by
// a goroutine, so the playback loop can stream frames without a live voice
// session.
func requestTestVoice() (*discordgo.VoiceConnection, func()) {
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 256)}
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-vc.OpusSend:
			case <-stop:
				return
			}
		}
	}()
	return vc, func() { close(stop) }
}

// waitRequestBound blocks until request is the active admission with a live
// stop signal.
func waitRequestBound(t *testing.T, p *Player, request *PlaybackRequest) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		p.activeMu.Lock()
		bound := p.activeRequest == request && p.stopSignal != nil
		p.activeMu.Unlock()
		if bound {
			return
		}
		select {
		case <-deadline:
			t.Fatal("playback request never bound")
		case <-time.After(time.Millisecond):
		}
	}
}

func startRequestSong(t *testing.T, p *Player, request *PlaybackRequest, vc *discordgo.VoiceConnection) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	data := &LoadResult{ffmpegOut: fakeInfiniteReader{}, VideoID: "req-song", Title: "req song", Duration: time.Hour}
	go func() { done <- p.PlayWithRequest(context.Background(), data, vc, 1, request) }()
	waitRequestBound(t, p, request)
	return done
}

func waitRequestReturned(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("playback returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("playback did not return after the request stop")
	}
}

func requestOwner(p *Player) *PlaybackRequest {
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	return p.activeRequest
}

// --- tests ---

// A request stopped before it binds must never start playback.
func TestPlaybackRequestPreStopRefused(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	request := &PlaybackRequest{}
	request.RequestStop()
	data := &LoadResult{VideoID: "stale", Title: "stale"}
	if err := p.PlayWithRequest(context.Background(), data, nil, 1, request); err != nil {
		t.Fatalf("pre-stopped request returned error: %v", err)
	}
	if p.IsPlaying() {
		t.Fatal("pre-stopped request started playback")
	}
	if requestOwner(p) != nil {
		t.Fatal("pre-stopped request became the active owner")
	}
}

// A stop that races the initial Player.mutex must still prevent the bind.
func TestPlaybackRequestStopRacingBind(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	vc, stopDrain := requestTestVoice()
	defer stopDrain()
	request := &PlaybackRequest{}
	p.mutex.Lock()
	done := make(chan error, 1)
	data := &LoadResult{VideoID: "racing", Title: "racing"}
	go func() { done <- p.PlayWithRequest(context.Background(), data, vc, 2, request) }()
	request.RequestStop()
	p.StopPlaybackRequest(request)
	p.mutex.Unlock()
	waitRequestReturned(t, done)
	if p.IsPlaying() {
		t.Fatal("a request stopped while waiting on Player.mutex started playback")
	}
	if requestOwner(p) != nil {
		t.Fatal("a request stopped while waiting on Player.mutex was bound")
	}
}

// A stop that races admission after Player.mutex is held but before activeMu
// admission must still be observed, regardless of which waiter gets activeMu
// first.
func TestPlaybackRequestStopRacingAdmissionLock(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	request := &PlaybackRequest{}
	data := &LoadResult{VideoID: "admission-edge", Title: "admission edge"}
	done := make(chan error, 1)
	vc, stopDrain := requestTestVoice()
	defer stopDrain()

	p.activeMu.Lock()
	go func() { done <- p.PlayWithRequest(context.Background(), data, vc, 3, request) }()
	deadline := time.Now().Add(2 * time.Second)
	for p.mutex.TryLock() {
		p.mutex.Unlock()
		if time.Now().After(deadline) {
			request.RequestStop()
			p.activeMu.Unlock()
			t.Fatal("playback did not reach the activeMu admission boundary")
		}
		time.Sleep(time.Millisecond)
	}

	stopDone := make(chan struct{})
	go func() {
		p.StopPlaybackRequest(request)
		close(stopDone)
	}()
	for !request.IsStopped() {
		if time.Now().After(deadline) {
			request.RequestStop()
			p.activeMu.Unlock()
			t.Fatal("targeted stop did not mark the request before waiting on activeMu")
		}
		time.Sleep(time.Millisecond)
	}
	p.activeMu.Unlock()
	<-stopDone
	waitRequestReturned(t, done)
	if p.IsPlaying() || requestOwner(p) != nil {
		t.Fatal("a request stopped at the admission lock boundary became active")
	}
}

// A stale request handle must never stop a newer active admission, and a fresh
// request must be able to replay after the prior one stopped.
func TestPlaybackRequestStaleHandleDoesNotStopNewer(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	vc, stopDrain := requestTestVoice()
	defer stopDrain()

	first := &PlaybackRequest{}
	firstDone := startRequestSong(t, p, first, vc)
	p.StopPlaybackRequest(first)
	waitRequestReturned(t, firstDone)
	if p.IsPlaying() {
		t.Fatal("first request stayed active after its stop")
	}

	second := &PlaybackRequest{}
	secondDone := startRequestSong(t, p, second, vc)
	// A stale handle (never bound) must not touch the active second admission.
	p.StopPlaybackRequest(&PlaybackRequest{})
	if requestOwner(p) != second || !p.IsPlaying() {
		t.Fatal("a stale request handle stopped or replaced the active admission")
	}
	// Repeating the stop on the same handle is idempotent and safe.
	p.StopPlaybackRequest(second)
	p.StopPlaybackRequest(second)
	waitRequestReturned(t, secondDone)
}

// A completed request token remains harmless while a distinct newer request
// is active. This covers the stale-completed-handle case, not only an empty
// handle that was never admitted.
func TestPlaybackRequestCompletedHandleDoesNotStopNewer(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	vc, stopDrain := requestTestVoice()
	defer stopDrain()

	completed := &PlaybackRequest{}
	finite := &LoadResult{
		ffmpegOut: io.NopCloser(bytes.NewReader(make([]byte, 960*2*2))),
		VideoID:   "completed-request",
		Title:     "completed request",
		Duration:  time.Second,
	}
	if err := p.PlayWithRequest(context.Background(), finite, vc, 4, completed); err != nil {
		t.Fatalf("completed request returned error: %v", err)
	}
	if completed.IsStopped() || requestOwner(p) != nil {
		t.Fatal("completed request was stopped or remained active")
	}

	newer := &PlaybackRequest{}
	newerDone := startRequestSong(t, p, newer, vc)
	p.StopPlaybackRequest(completed)
	if requestOwner(p) != newer || !p.IsPlaying() {
		t.Fatal("a completed request handle stopped or replaced a newer admission")
	}
	p.StopPlaybackRequest(newer)
	waitRequestReturned(t, newerDone)
}

// A stop immediately after activeRequest is published must survive startup
// initialization and must not be misreported as a voice failure.
func TestPlaybackRequestStopImmediatelyAfterBind(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	vc, stopDrain := requestTestVoice()
	defer stopDrain()
	request := &PlaybackRequest{}
	done := startRequestSong(t, p, request, vc)
	p.StopPlaybackRequest(request)
	waitRequestReturned(t, done)
	if !p.stopping.Load() {
		t.Fatal("targeted stop state was cleared during admission startup")
	}
	for {
		select {
		case notification := <-p.Notifications:
			if notification.Event == PlaybackVoiceFailure {
				t.Fatal("targeted stop after bind was misreported as a voice failure")
			}
		default:
			return
		}
	}
}

// The same request handle reused across admission kinds must stay stopped: once
// stopped for a song admission it must not start a following announcement.
func TestPlaybackRequestSameRequestReuseStaysStopped(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	vc, stopDrain := requestTestVoice()
	defer stopDrain()

	request := &PlaybackRequest{}
	songDone := startRequestSong(t, p, request, vc)
	p.StopPlaybackRequest(request)
	waitRequestReturned(t, songDone)

	tts := &TTSPlayback{Samples: make([]int16, 960*2*50)}
	if err := p.PlayAnnouncementWithRequest(context.Background(), tts, vc, 4, request); err != nil {
		t.Fatalf("reusing a stopped request returned error: %v", err)
	}
	if p.IsPlaying() {
		t.Fatal("a stopped request started a following announcement admission")
	}
}

// A pre-stopped request must skip a standalone announcement without starting it.
func TestPlaybackRequestPreStoppedAnnouncementRefused(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	request := &PlaybackRequest{}
	request.RequestStop()
	if err := p.PlayAnnouncementWithRequest(context.Background(), &TTSPlayback{Samples: make([]int16, 960*2)}, nil, 3, request); err != nil {
		t.Fatalf("pre-stopped announcement returned error: %v", err)
	}
	if p.IsPlaying() {
		t.Fatal("pre-stopped announcement started playback")
	}
	if requestOwner(p) != nil {
		t.Fatal("pre-stopped announcement became the active owner")
	}
}

// Cancelling the context of an active admission must end playback even without
// a request stop.
func TestPlaybackRequestContextCancelStops(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	vc, stopDrain := requestTestVoice()
	defer stopDrain()
	ctx, cancel := context.WithCancel(context.Background())
	request := &PlaybackRequest{}
	done := make(chan error, 1)
	data := &LoadResult{ffmpegOut: fakeInfiniteReader{}, VideoID: "ctx", Title: "ctx", Duration: time.Hour}
	go func() { done <- p.PlayWithRequest(ctx, data, vc, 5, request) }()
	waitRequestBound(t, p, request)
	cancel()
	waitRequestReturned(t, done)
}

// A full Notifications channel must not block a targeted stop: the loop's
// terminal notification is bounded by the stop signal and context.
func TestPlaybackRequestStopWithBlockedNotifications(t *testing.T) {
	p, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	// Fill the notification buffer and never drain it.
	for len(p.Notifications) < cap(p.Notifications) {
		p.Notifications <- PlaybackNotification{}
	}
	vc, stopDrain := requestTestVoice()
	defer stopDrain()
	request := &PlaybackRequest{}
	done := startRequestSong(t, p, request, vc)
	p.StopPlaybackRequest(request)
	waitRequestReturned(t, done)
}
