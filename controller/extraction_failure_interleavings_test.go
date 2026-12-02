package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"beatbot/audio"
	"beatbot/youtube"
	"github.com/bwmarrin/discordgo"
)

func failureProgressPlayer(items []*GuildQueueItem, resolver func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error)) *GuildPlayer {
	channelID := "voice"
	return &GuildPlayer{
		Queue:           &GuildQueue{Items: items, notifications: make(chan QueueEvent, 10)},
		Player:          &audio.Player{Notifications: make(chan audio.PlaybackNotification, 10)},
		VoiceConnection: &discordgo.VoiceConnection{},
		VoiceChannelID:  &channelID,
		playbackState:   newPlaybackState(),
		streamResolver:  resolver,
	}
}

func waitReadyForFailureTest(t *testing.T, item *GuildQueueItem) {
	t.Helper()
	select {
	case <-item.streamReady:
	case <-time.After(2 * time.Second):
		t.Fatalf("stream resolution for %s did not settle", item.Video.VideoID)
	}
}

func waitQueueHead(t *testing.T, p *GuildPlayer, want *GuildQueueItem) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		if p.GetNext() == want {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("queue head = %v, want item %s", p.GetNext(), want.Video.VideoID)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestFailedIdleHeadAdvancesForGenericAndAgeRestriction(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "generic extraction error", err: errors.New("synthetic extraction failure")},
		{name: "age restricted sentinel", err: youtube.ErrAgeRestricted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "head"}, streamReady: make(chan struct{})}
			successor := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "successor"}, streamReady: make(chan struct{})}
			p := failureProgressPlayer([]*GuildQueueItem{head, successor}, func(_ context.Context, video youtube.VideoResponse) (*youtube.YoutubeStream, error) {
				if video.VideoID == "head" {
					return nil, tc.err
				}
				return &youtube.YoutubeStream{VideoID: video.VideoID, StreamURL: "https://example.invalid/audio"}, nil
			})
			p.handleAdd(QueueEvent{Type: EventAdd, Item: head})
			p.handleAdd(QueueEvent{Type: EventAdd, Item: successor})
			waitReadyForFailureTest(t, head)
			waitReadyForFailureTest(t, successor)
			waitQueueHead(t, p, successor)
		})
	}
}

func TestFailedSuccessiveIdleHeadsAdvanceToFirstResolvedSuccessor(t *testing.T) {
	first := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "first"}, streamReady: make(chan struct{})}
	second := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "second"}, streamReady: make(chan struct{})}
	third := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "third"}, streamReady: make(chan struct{})}
	p := failureProgressPlayer([]*GuildQueueItem{first, second, third}, func(_ context.Context, video youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		if video.VideoID != "third" {
			return nil, errors.New("synthetic failure")
		}
		return &youtube.YoutubeStream{VideoID: video.VideoID, StreamURL: "https://example.invalid/audio"}, nil
	})
	p.handleAdd(QueueEvent{Type: EventAdd, Item: first})
	p.handleAdd(QueueEvent{Type: EventAdd, Item: second})
	waitReadyForFailureTest(t, first)
	waitReadyForFailureTest(t, second)
	waitReadyForFailureTest(t, third)
	waitQueueHead(t, p, third)
}

func TestDuplicateAddKicksResolveFailedHeadOnlyOnce(t *testing.T) {
	head := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "head"}, streamReady: make(chan struct{})}
	successor := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "next"}, streamReady: make(chan struct{})}
	var calls atomic.Int32
	p := failureProgressPlayer([]*GuildQueueItem{head, successor}, func(_ context.Context, video youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		calls.Add(1)
		if video.VideoID == "head" {
			return nil, errors.New("synthetic failure")
		}
		return &youtube.YoutubeStream{VideoID: video.VideoID, StreamURL: "https://example.invalid/audio"}, nil
	})
	for range 8 {
		p.handleAdd(QueueEvent{Type: EventAdd, Item: head})
	}
	p.handleAdd(QueueEvent{Type: EventAdd, Item: successor})
	waitReadyForFailureTest(t, head)
	waitReadyForFailureTest(t, successor)
	waitQueueHead(t, p, successor)
	if got := calls.Load(); got != 2 {
		t.Fatalf("resolver calls = %d, want one per distinct queued item", got)
	}
}

func TestFailedHeadDoesNotAdvanceAfterConcurrentRemoveOrClear(t *testing.T) {
	for _, action := range []string{"remove", "clear"} {
		t.Run(action, func(t *testing.T) {
			head := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "head"}, streamReady: make(chan struct{})}
			successor := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "successor"}, streamReady: make(chan struct{})}
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			p := failureProgressPlayer([]*GuildQueueItem{head, successor}, func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
				entered <- struct{}{}
				<-release
				return nil, errors.New("synthetic failure")
			})
			p.handleAdd(QueueEvent{Type: EventAdd, Item: head})
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("head extraction did not start")
			}
			if action == "remove" {
				p.Remove(1)
			} else {
				p.Clear()
			}
			close(release)
			waitReadyForFailureTest(t, head)
			if action == "remove" {
				if p.GetNext() != successor {
					t.Fatal("failed removed head altered the successor")
				}
			} else if !p.IsEmpty() {
				t.Fatal("failed cleared head repopulated or advanced the cleared queue")
			}
		})
	}
}

func TestFailedHeadDoesNotAdvanceWhilePlaybackIsActive(t *testing.T) {
	head := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "head"}, streamReady: make(chan struct{})}
	successor := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "successor"}, streamReady: make(chan struct{})}
	p := failureProgressPlayer([]*GuildQueueItem{head, successor}, func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		return nil, errors.New("synthetic failure")
	})
	p.playbackState.SetCurrent(SongInfo{VideoID: "currently-playing", Title: "currently playing"})
	p.handleAdd(QueueEvent{Type: EventAdd, Item: head})
	waitReadyForFailureTest(t, head)
	if got := p.GetNext(); got != head {
		t.Fatalf("active playback advanced failed head: got %v", got)
	}
}

func TestFailedHeadDoesNotAdvanceDuringVoiceRecoveryButRecoveryCanResumeQueue(t *testing.T) {
	head := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "head"}, streamReady: make(chan struct{})}
	successor := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "successor"}, streamReady: make(chan struct{})}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	p := failureProgressPlayer([]*GuildQueueItem{head, successor}, func(_ context.Context, video youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		if video.VideoID == "head" {
			entered <- struct{}{}
			<-release
			return nil, errors.New("synthetic failure")
		}
		return &youtube.YoutubeStream{VideoID: video.VideoID, StreamURL: "https://example.invalid/audio"}, nil
	})
	p.configureVoiceRecovery(3)
	p.handleAdd(QueueEvent{Type: EventAdd, Item: head})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("head extraction did not start")
	}
	recoveryCtx, ok := p.beginVoiceRecovery()
	if !ok {
		t.Fatal("beginVoiceRecovery was not admitted")
	}
	if _, _, _, ok := p.detachVoiceForRecovery(recoveryCtx); !ok {
		t.Fatal("detachVoiceForRecovery failed")
	}
	close(release)
	waitReadyForFailureTest(t, head)
	if got := p.GetNext(); got != head {
		t.Fatalf("failed head advanced while recovery gate was active: got %v", got)
	}
	if !p.commitVoiceRecovery(recoveryCtx, &discordgo.VoiceConnection{}, nil) {
		t.Fatal("commitVoiceRecovery failed")
	}
	p.handleAdd(QueueEvent{Type: EventAdd, Item: successor})
	waitReadyForFailureTest(t, successor)
	waitQueueHead(t, p, successor)
}

func TestFailedOldHeadWithDuplicateVideoIDCannotRemoveReplacement(t *testing.T) {
	oldHead := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "duplicate"}, streamReady: make(chan struct{})}
	replacement := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "duplicate"}, streamReady: make(chan struct{})}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	p := failureProgressPlayer([]*GuildQueueItem{oldHead}, func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		entered <- struct{}{}
		<-release
		return nil, errors.New("synthetic failure")
	})
	// Hold transition admission so the old resolver can settle but cannot start
	// its advance until the same-ID replacement has become the queue head.
	p.playbackEventsMu.Lock()
	p.handleAdd(QueueEvent{Type: EventAdd, Item: oldHead})
	select {
	case <-entered:
	case <-time.After(time.Second):
		p.playbackEventsMu.Unlock()
		t.Fatal("old head extraction did not start")
	}
	close(release)
	waitReadyForFailureTest(t, oldHead)
	p.Queue.Mutex.Lock()
	p.Queue.Items[0] = replacement
	p.Queue.Mutex.Unlock()
	p.playbackEventsMu.Unlock()
	// This synchronous call is a barrier for the same failure admission path;
	// the resolver's own call is also released and must observe the replacement.
	p.advanceFailedIdleHead(oldHead)
	if got := p.GetNext(); got != replacement {
		t.Fatalf("old failure removed/replaced the fresh same-ID item: got %v", got)
	}
}

func TestFailedHeadWaitDoesNotClaimLoadAfterPlaybackBecomesActive(t *testing.T) {
	head := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "head"}, streamReady: make(chan struct{})}
	successor := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "successor"}, streamReady: make(chan struct{})}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	p := failureProgressPlayer([]*GuildQueueItem{head, successor}, func(_ context.Context, video youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		if video.VideoID == "head" {
			return nil, errors.New("synthetic failure")
		}
		entered <- struct{}{}
		<-release
		return &youtube.YoutubeStream{VideoID: video.VideoID, StreamURL: "https://example.invalid/audio"}, nil
	})
	p.handleAdd(QueueEvent{Type: EventAdd, Item: head})
	waitReadyForFailureTest(t, head)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("failure advance did not begin resolving its successor")
	}
	// Simulate a competing playback transition after the successor wrapper has
	// begun waiting for its URL but before its idle admission check.
	p.playbackState.SetCurrent(SongInfo{VideoID: "new-current", Title: "new current"})
	close(release)
	waitReadyForFailureTest(t, successor)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		p.playbackEventsMu.Lock()
		activeLoadCount := len(p.playbackItemLoads)
		p.playbackEventsMu.Unlock()
		if activeLoadCount == 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if got := p.GetNext(); got != successor {
		t.Fatalf("active playback transition removed successor: got %v", got)
	}
	if successor.LoadResult != nil {
		t.Fatal("active playback transition started a cached successor load")
	}
}

func TestFailedIdleHeadWaitsWhenActivePlaybackDataIsSetBeforeIsPlaying(t *testing.T) {
	head := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "head"}, streamReady: make(chan struct{})}
	successor := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "successor"}, streamReady: make(chan struct{})}
	p := failureProgressPlayer([]*GuildQueueItem{head, successor}, func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		return nil, errors.New("synthetic failure")
	})
	competing := &audio.LoadResult{PlaybackEpoch: p.playbackEpoch.Load(), VideoID: "competing"}
	p.activePlaybackData = competing // models the interval before Player.IsPlaying flips true
	p.handleAdd(QueueEvent{Type: EventAdd, Item: head})
	waitReadyForFailureTest(t, head)
	if got := p.GetNext(); got != head {
		t.Fatalf("failure advanced while another load owned playback admission: got %v", got)
	}
}

func installPCMFFmpeg(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nif [ -n \"$FFMPEG_MARKER\" ]; then : > \"$FFMPEG_MARKER\"; fi\nsleep \"${FFMPEG_DELAY:-0}\"\nhead -c \"${FFMPEG_BYTES:-3840}\" /dev/zero\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func makePCMResult(t *testing.T, epoch, requestID uint64, videoID string, byteCount int, delay string) *audio.LoadResult {
	t.Helper()
	installPCMFFmpeg(t)
	t.Setenv("FFMPEG_BYTES", fmt.Sprint(byteCount))
	t.Setenv("FFMPEG_DELAY", delay)
	loader := audio.NewLoader()
	go loader.Load(context.Background(), audio.LoadJob{
		PlaybackEpoch: epoch,
		LoadRequestID: requestID,
		URL:           "fake://pcm",
		VideoID:       videoID,
		Title:         videoID,
		Duration:      10 * time.Second,
	})
	deadline := time.After(4 * time.Second)
	for {
		select {
		case event := <-loader.Notifications:
			switch event.Event {
			case audio.PlaybackLoaded:
				if event.LoadResult == nil {
					t.Fatal("loader reported loaded without a result")
				}
				return event.LoadResult
			case audio.PlaybackLoadError:
				if event.Error != nil {
					t.Fatalf("fake ffmpeg load failed: %v", *event.Error)
				}
				t.Fatal("fake ffmpeg load failed")
			}
		case <-deadline:
			t.Fatal("timed out creating PCM load result")
		}
	}
}

func waitPlaybackEvent(t *testing.T, player *audio.Player, eventType audio.PlaybackNotificationType, videoID string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case event := <-player.Notifications:
			if event.Event == eventType && event.VideoID != nil && *event.VideoID == videoID {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s for %s", eventType, videoID)
		}
	}
}

func installOpusDrain(t *testing.T, p *GuildPlayer) {
	t.Helper()
	p.VoiceConnection.OpusSend = make(chan []byte, 128)
	go func() {
		for range p.VoiceConnection.OpusSend {
		}
	}()
	t.Cleanup(func() { close(p.VoiceConnection.OpusSend) })
}

func useInitializedAudioPlayer(t *testing.T, p *GuildPlayer) {
	t.Helper()
	player, err := audio.NewPlayer()
	if err != nil {
		t.Fatalf("create audio player: %v", err)
	}
	p.Player = player
}

func TestIdleFailureIntentRekicksAfterOldPlaybackWrapperCleanup(t *testing.T) {
	oldData := makePCMResult(t, 0, 11, "old-playing", 384000, "0")
	nextData := makePCMResult(t, 0, 12, "successor", 3840, "0")
	installPCMFFmpeg(t)
	failed := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "failed"}, streamReady: make(chan struct{})}
	next := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "successor"}, Stream: &youtube.YoutubeStream{VideoID: "successor", StreamURL: "https://example.invalid/audio"}, LoadResult: nextData, streamReady: make(chan struct{})}
	close(next.streamReady)
	p := failureProgressPlayer([]*GuildQueueItem{failed, next}, func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		return nil, errors.New("synthetic extraction failure")
	})
	useInitializedAudioPlayer(t, p)
	installOpusDrain(t, p)
	go p.play(context.Background(), oldData)
	waitPlaybackEvent(t, p.Player, audio.PlaybackStarted, "old-playing")

	// Hold the old wrapper's deferred cleanup after the audio invocation exits.
	p.playbackEventsMu.Lock()
	deadline := time.Now().Add(4 * time.Second)
	for p.Player.IsPlaying() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if p.Player.IsPlaying() {
		p.playbackEventsMu.Unlock()
		t.Fatal("old playback did not finish while its wrapper cleanup was held")
	}
	if p.activePlaybackData != oldData {
		p.playbackEventsMu.Unlock()
		t.Fatal("expected old wrapper to retain activePlaybackData until cleanup lock is released")
	}
	p.handleAdd(QueueEvent{Type: EventAdd, Item: failed})
	waitReadyForFailureTest(t, failed)
	p.playbackEventsMu.Unlock()
	waitPlaybackEvent(t, p.Player, audio.PlaybackStarted, "successor")
	waitPlaybackEvent(t, p.Player, audio.PlaybackCompleted, "successor")
	noDuplicateTimer := time.NewTimer(100 * time.Millisecond)
	defer noDuplicateTimer.Stop()
	for {
		select {
		case event := <-p.Player.Notifications:
			if event.Event == audio.PlaybackStarted && event.VideoID != nil && *event.VideoID == "successor" {
				t.Fatal("successor was played more than once")
			}
		case <-noDuplicateTimer.C:
			return
		}
	}
}

func TestFailureIdleIntentAttachesToAlreadyInFlightSuccessorLoad(t *testing.T) {
	installPCMFFmpeg(t)
	marker := filepath.Join(t.TempDir(), "ffmpeg.started")
	t.Setenv("FFMPEG_MARKER", marker)
	t.Setenv("FFMPEG_DELAY", "0.15")
	failed := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "failed"}, streamReady: make(chan struct{})}
	next := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "inflight"}, Stream: &youtube.YoutubeStream{VideoID: "inflight", StreamURL: "https://example.invalid/audio"}, streamReady: make(chan struct{})}
	close(next.streamReady)
	p := failureProgressPlayer([]*GuildQueueItem{failed, next}, func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		return nil, errors.New("failed head")
	})
	useInitializedAudioPlayer(t, p)
	p.Loader = audio.NewLoader()
	installOpusDrain(t, p)
	p.loadListenerStop = make(chan struct{})
	p.listenForLoadEvents()
	defer close(p.loadListenerStop)
	p.startTaggedLoad(context.Background(), next)
	deadline := time.After(time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("successor loader did not start before failure intent attached")
		case <-time.After(time.Millisecond):
		}
	}
	p.handleAdd(QueueEvent{Type: EventAdd, Item: failed})
	waitReadyForFailureTest(t, failed)
	waitPlaybackEvent(t, p.Player, audio.PlaybackStarted, "inflight")
	waitPlaybackEvent(t, p.Player, audio.PlaybackCompleted, "inflight")
	if got := p.GetNext(); got != next {
		t.Fatalf("in-flight successor changed during idle admission: got %v", got)
	}
}

func TestUserJoinInvalidatesPendingFailedHeadPlaybackIntent(t *testing.T) {
	data := makePCMResult(t, 0, 44, "successor", 3840, "0")
	item := &GuildQueueItem{
		Video:      youtube.VideoResponse{VideoID: "successor"},
		Stream:     &youtube.YoutubeStream{VideoID: "successor", StreamURL: "https://example.invalid/audio"},
		LoadResult: data,
		streamReady: func() chan struct{} {
			ready := make(chan struct{})
			close(ready)
			return ready
		}(),
	}
	p := failureProgressPlayer([]*GuildQueueItem{item}, func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		return nil, errors.New("unused")
	})
	useInitializedAudioPlayer(t, p)
	installOpusDrain(t, p)
	p.playbackEventsMu.Lock()
	p.idleAdvanceItem, p.idleAdvanceEpoch = item, 0
	p.playbackEventsMu.Unlock()
	generation := p.beginUserVoiceJoin()
	p.finishFailedUserVoiceJoin(generation)
	p.playWithIdleGuard(context.Background(), data, item)
	if p.idleAdvanceItem != nil {
		t.Fatalf("user join retained stale idle advance intent for %s", p.idleAdvanceItem.Video.VideoID)
	}
	select {
	case event := <-p.Player.Notifications:
		if event.Event == audio.PlaybackStarted && event.VideoID != nil && *event.VideoID == "successor" {
			t.Fatal("stale pre-join load started playback after the join epoch changed")
		}
	case <-time.After(100 * time.Millisecond):
	}
}

func TestStaleSameItemResultCannotClearNewerIdleIntent(t *testing.T) {
	newResult := makePCMResult(t, 0, 91, "same-video", 3840, "0")
	newResult.LoadRequestID = 91
	staleResult := &audio.LoadResult{PlaybackEpoch: 0, LoadRequestID: 90, VideoID: "same-video", Title: "stale"}
	item := &GuildQueueItem{
		Video:      youtube.VideoResponse{VideoID: "same-video", Title: "same video"},
		Stream:     &youtube.YoutubeStream{VideoID: "same-video", StreamURL: "https://example.invalid/audio"},
		LoadResult: newResult,
		streamReady: func() chan struct{} {
			ready := make(chan struct{})
			close(ready)
			return ready
		}(),
	}
	p := failureProgressPlayer([]*GuildQueueItem{item}, func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		return nil, errors.New("unused")
	})
	useInitializedAudioPlayer(t, p)
	installOpusDrain(t, p)
	p.playbackEventsMu.Lock()
	p.idleAdvanceItem, p.idleAdvanceEpoch = item, 0
	p.playbackEventsMu.Unlock()

	// A is a stale result for the same queue-item pointer and playback epoch;
	// B has replaced it with a newer request ID and is still the intended load.
	p.playWithIdleGuard(context.Background(), staleResult, item)
	p.playbackEventsMu.Lock()
	intentItem, intentEpoch := p.idleAdvanceItem, p.idleAdvanceEpoch
	p.playbackEventsMu.Unlock()
	if intentItem != item || intentEpoch != newResult.PlaybackEpoch {
		t.Fatalf("stale result cleared or changed B's idle intent: item=%p epoch=%d", intentItem, intentEpoch)
	}

	go p.playWithIdleGuard(context.Background(), newResult, item)
	waitPlaybackEvent(t, p.Player, audio.PlaybackStarted, "same-video")
	p.playbackEventsMu.Lock()
	active := p.activePlaybackData
	p.playbackEventsMu.Unlock()
	if active != newResult {
		t.Fatalf("active playback result = %p, want newer result B %p", active, newResult)
	}
	waitPlaybackEvent(t, p.Player, audio.PlaybackCompleted, "same-video")
	p.playbackEventsMu.Lock()
	intentItem = p.idleAdvanceItem
	p.playbackEventsMu.Unlock()
	if intentItem != nil {
		t.Fatal("accepted result B left its idle intent pending")
	}
}
