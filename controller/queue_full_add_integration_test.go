package controller

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"beatbot/audio"
	"beatbot/youtube"
	"github.com/bwmarrin/discordgo"
)

func installFastFailFFmpeg(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func newFullNotificationPlayer(resolver func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error)) *GuildPlayer {
	notifications := make(chan QueueEvent, 1)
	notifications <- QueueEvent{Type: EventClear}
	channelID := "voice"
	return &GuildPlayer{
		Queue:             &GuildQueue{notifications: notifications},
		Player:            &audio.Player{Notifications: make(chan audio.PlaybackNotification, 20)},
		Loader:            audio.NewLoader(),
		VoiceConnection:   &discordgo.VoiceConnection{},
		VoiceChannelID:    &channelID,
		playbackState:     newPlaybackState(),
		streamResolver:    resolver,
		playbackLoads:     make(map[uint64]*GuildQueueItem),
		playbackItemLoads: make(map[*GuildQueueItem]uint64),
		loadListenerStop:  make(chan struct{}),
	}
}

func waitForAddItem(t *testing.T, p *GuildPlayer) *GuildQueueItem {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		p.Queue.Mutex.Lock()
		if len(p.Queue.Items) > 0 {
			item := p.Queue.Items[0]
			p.Queue.Mutex.Unlock()
			return item
		}
		p.Queue.Mutex.Unlock()
		time.Sleep(time.Millisecond)
	}
	t.Fatal("Add did not insert the queue item")
	return nil
}

func assertNoLoaderEvent(t *testing.T, loader *audio.Loader, duration time.Duration) {
	t.Helper()
	select {
	case event := <-loader.Notifications:
		t.Fatalf("unexpected loader event after item left queue: %s", event.Event)
	case <-time.After(duration):
	}
}

func TestFullNotificationFallbackStartsRealHeadLoadOnceAcrossRecovery(t *testing.T) {
	installFastFailFFmpeg(t)
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var resolverCalls atomic.Int32
	p := newFullNotificationPlayer(func(_ context.Context, video youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		resolverCalls.Add(1)
		entered <- struct{}{}
		<-release
		return &youtube.YoutubeStream{StreamURL: "https://example.invalid/audio", VideoID: video.VideoID}, nil
	})
	p.listenForLoadEvents()
	defer close(p.loadListenerStop)
	p.Add(context.Background(), youtube.VideoResponse{VideoID: "head", Title: "head"}, "user", "token", "app", nil)
	item := waitForAddItem(t, p)
	item.MaxAttempts = 1 // make the first real FFmpeg failure observable as removal
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("full-buffer fallback did not begin resolving the actual queue head")
	}

	// Duplicate the add kick while the first extraction is still in flight.
	go p.handleAdd(QueueEvent{Type: EventAdd, Item: item})
	go p.handleAdd(QueueEvent{Type: EventAdd, Item: item})

	// Detach and commit a recovery while resolution is blocked. The queue item
	// remains the head, so its once-guarded resolution should feed one fresh load.
	p.configureVoiceRecovery(3)
	recoveryCtx, ok := p.beginVoiceRecovery()
	if !ok {
		t.Fatal("beginVoiceRecovery was not admitted")
	}
	_, channelID, _, ok := p.detachVoiceForRecovery(recoveryCtx)
	if !ok {
		t.Fatal("detachVoiceForRecovery failed")
	}
	if channelID != "voice" {
		t.Fatalf("detached voice channel = %q, want voice", channelID)
	}
	if !p.commitVoiceRecovery(recoveryCtx, &discordgo.VoiceConnection{}, nil) {
		t.Fatal("commitVoiceRecovery failed")
	}
	close(release)
	if got := resolverCalls.Load(); got != 1 {
		t.Fatalf("resolver ran %d times for duplicate kicks and recovery; want once", got)
	}
	deadline := time.After(2 * time.Second)
	for {
		if p.IsEmpty() {
			break
		}
		select {
		case <-deadline:
			t.Fatal("actual FFmpeg failure did not advance the head: one-attempt item remains queued")
		case <-time.After(time.Millisecond):
		}
	}
	p.playbackLoadsMu.Lock()
	registered := len(p.playbackItemLoads)
	p.playbackLoadsMu.Unlock()
	if registered != 0 {
		t.Fatalf("load request remains registered after fast failure: %d", registered)
	}
}

func TestFullNotificationFallbackDoesNotLoadRemovedOrClearedItem(t *testing.T) {
	for _, action := range []string{"remove", "clear"} {
		t.Run(action, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			p := newFullNotificationPlayer(func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
				entered <- struct{}{}
				<-release
				return &youtube.YoutubeStream{StreamURL: "https://example.invalid/audio"}, nil
			})
			p.Add(context.Background(), youtube.VideoResponse{VideoID: action, Title: action}, "user", "token", "app", nil)
			item := waitForAddItem(t, p)
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("fallback did not start resolving")
			}

			finished := make(chan struct{})
			go func() {
				if action == "remove" {
					p.Remove(1)
				} else {
					p.Clear()
				}
				close(finished)
			}()
			select {
			case <-finished:
			case <-time.After(time.Second):
				close(release)
				t.Fatal(action + " blocked on the queue lock while stream resolution was pending")
			}
			close(release)
			select {
			case <-item.streamReady:
			case <-time.After(time.Second):
				t.Fatal("removed item resolver did not settle")
			}
			assertNoLoaderEvent(t, p.Loader, 100*time.Millisecond)
			p.playbackLoadsMu.Lock()
			registered := len(p.playbackLoads)
			p.playbackLoadsMu.Unlock()
			if registered != 0 {
				t.Fatalf("removed item left %d tagged load requests", registered)
			}
		})
	}
}
