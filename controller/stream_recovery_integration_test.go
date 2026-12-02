package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"beatbot/audio"
	"beatbot/youtube"
)

func installRecoveryFakeFFmpeg(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	binary := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nhead -c 3840 /dev/zero\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := os.Getenv("PATH")
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+oldPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Setenv("PATH", oldPath) })
}

func waitForResolvedStream(t *testing.T, item *GuildQueueItem) {
	t.Helper()
	select {
	case <-item.streamReady:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stream resolution")
	}
}

func waitForItemLoadResult(t *testing.T, p *GuildPlayer, item *GuildQueueItem) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		p.playbackEventsMu.Lock()
		loaded := item.LoadResult != nil
		p.playbackEventsMu.Unlock()
		if loaded {
			return
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for the promoted item load")
		case <-ticker.C:
		}
	}
}

func TestBusySuccessorPrefetchSurvivesRecoveryAndPromotesUnderNewEpoch(t *testing.T) {
	installRecoveryFakeFFmpeg(t)
	head := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "old-head", Title: "old-head"}, streamReady: make(chan struct{})}
	close(head.streamReady)
	successor := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "successor", Title: "successor"}, streamReady: make(chan struct{})}
	queue := &GuildQueue{Items: []*GuildQueueItem{head, successor}, notifications: make(chan QueueEvent, 2)}
	p := &GuildPlayer{GuildID: "g", Queue: queue, Loader: audio.NewLoader(), playbackState: newPlaybackState()}
	p.playbackEpoch.Store(1)
	busy := make(chan struct{})
	retrying := make(chan struct{})
	release := make(chan struct{})
	var attempts atomic.Int32
	p.streamResolver = func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		n := attempts.Add(1)
		if n == 1 {
			close(busy)
			return nil, youtube.ErrStreamBusy
		}
		if n == 2 {
			close(retrying)
		}
		<-release
		return &youtube.YoutubeStream{StreamURL: "https://fresh.example/audio", VideoID: "successor"}, nil
	}
	p.handleAdd(QueueEvent{Type: EventAdd, Item: successor})
	select {
	case <-busy:
	case <-time.After(2 * time.Second):
		t.Fatal("successor prefetch did not hit extractor contention")
	}
	select {
	case <-retrying:
	case <-time.After(2 * time.Second):
		t.Fatal("successor resolver did not remain queued for retry")
	}

	// Model recovery invalidation/commit while the item-owned resolver is waiting.
	p.playbackEventsMu.Lock()
	p.invalidatePlaybackEpochLocked()
	newEpoch := p.playbackEpoch.Load()
	p.playbackRecovering.Store(false)
	p.playbackEventsMu.Unlock()
	queue.Mutex.Lock()
	queue.Items = queue.Items[1:]
	queue.Mutex.Unlock()
	close(release)
	waitForResolvedStream(t, successor)
	if successor.Stream == nil || successor.Stream.StreamURL != "https://fresh.example/audio" {
		t.Fatalf("busy successor did not retain completed stream resolution: %+v", successor.Stream)
	}
	if got := p.GetNext(); got != successor {
		t.Fatalf("queue head after recovery = %v, want resolved successor", got)
	}
	nextDeadline := time.After(3 * time.Second)
	for p.playbackState.Next() == nil {
		select {
		case <-nextDeadline:
			t.Fatal("resolved successor was not promoted to playback next state")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	if got := p.playbackState.Next(); got == nil || got.VideoID != successor.Video.VideoID {
		t.Fatalf("promoted next-song state = %+v, want resolved successor", got)
	}
	var loaded audio.PlaybackNotification
	deadline := time.After(5 * time.Second)
	for loaded.Event != audio.PlaybackLoaded {
		select {
		case event := <-p.Loader.Notifications:
			if event.Event == audio.PlaybackLoadError {
				t.Fatalf("promoted successor failed to load: %v", event.Error)
			}
			if event.Event == audio.PlaybackLoaded {
				loaded = event
			}
		case <-deadline:
			t.Fatal("promoted successor did not load under the new epoch")
		}
	}
	if loaded.PlaybackEpoch != newEpoch {
		t.Fatalf("load epoch = %d, want recovery epoch %d", loaded.PlaybackEpoch, newEpoch)
	}
	if loaded.VideoID == nil || *loaded.VideoID != "successor" {
		t.Fatalf("loaded video = %v, want successor", loaded.VideoID)
	}
}

func TestBusyPrefetchForRemovedItemStopsWithoutLateStreamOrPlaybackEffects(t *testing.T) {
	item := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "removed", Title: "removed"}, streamReady: make(chan struct{})}
	p := &GuildPlayer{Queue: &GuildQueue{Items: []*GuildQueueItem{item}, notifications: make(chan QueueEvent, 1)}, playbackState: newPlaybackState()}
	var attempts atomic.Int32
	busy := make(chan struct{})
	p.streamResolver = func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		attempts.Add(1)
		close(busy)
		return nil, youtube.ErrStreamBusy
	}
	p.handleAdd(QueueEvent{Type: EventAdd, Item: item})
	select {
	case <-busy:
	case <-time.After(2 * time.Second):
		t.Fatal("prefetch did not start")
	}
	p.Queue.Mutex.Lock()
	p.Queue.Items = nil
	p.Queue.Mutex.Unlock()
	waitForResolvedStream(t, item)
	if got := attempts.Load(); got != 1 {
		t.Fatalf("resolver attempts = %d after removal, want 1", got)
	}
	if item.Stream != nil {
		t.Fatalf("removed item acquired a late stream: %+v", item.Stream)
	}
	if got := p.playbackState.Next(); got != nil {
		t.Fatalf("removed item changed playback next state: %+v", got)
	}
}

func Test403LoadErrorRefreshesBusyStreamThenLoadsWithNewURL(t *testing.T) {
	installRecoveryFakeFFmpeg(t)
	item := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "same-video", Title: "same-video"}, Stream: &youtube.YoutubeStream{StreamURL: "https://expired.example/audio"}, MaxAttempts: 3, streamReady: make(chan struct{})}
	close(item.streamReady)
	p := &GuildPlayer{
		Queue:  &GuildQueue{Items: []*GuildQueueItem{item}, notifications: make(chan QueueEvent, 2)},
		Loader: audio.NewLoader(), playbackState: newPlaybackState(), loadListenerStop: make(chan struct{}),
		playbackLoads: map[uint64]*GuildQueueItem{1: item}, playbackItemLoads: map[*GuildQueueItem]uint64{item: 1},
	}
	p.playbackState.SetCurrent(SongInfo{VideoID: "currently-playing"})
	const epoch uint64 = 12
	p.playbackEpoch.Store(epoch)
	var attempts atomic.Int32
	p.streamResolver = func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		if attempts.Add(1) == 1 {
			return nil, youtube.ErrStreamBusy
		}
		return &youtube.YoutubeStream{StreamURL: "https://refreshed.example/audio", VideoID: "same-video"}, nil
	}
	p.listenForLoadEvents()
	defer close(p.loadListenerStop)
	videoID := item.Video.VideoID
	failure := errors.New("403 Forbidden")
	p.Loader.Notifications <- audio.PlaybackNotification{PlaybackEpoch: epoch, LoadRequestID: 1, Event: audio.PlaybackLoadError, VideoID: &videoID, Error: &failure}
	waitForItemLoadResult(t, p, item)
	if got := attempts.Load(); got < 2 {
		t.Fatalf("stream resolver attempts = %d, want busy contention then refreshed URL", got)
	}
	if item.Stream == nil || item.Stream.StreamURL != "https://refreshed.example/audio" {
		t.Fatalf("403 recovery did not replace expired stream: %+v", item.Stream)
	}
	if item.LoadAttempts != 1 {
		t.Fatalf("403 load attempts = %d, want one refresh attempt", item.LoadAttempts)
	}
	if item.LoadResult == nil || item.LoadResult.PlaybackEpoch != epoch {
		t.Fatalf("refreshed load result = %+v, want current epoch %d", item.LoadResult, epoch)
	}
	if strings.Contains(item.Stream.StreamURL, "expired") {
		t.Fatal("expired stream URL survived refresh")
	}
}
