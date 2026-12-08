package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"beatbot/audio"
)

func TestPlaybackListenerStaysSingleAcrossResetAndDropsDequeuedOldEpoch(t *testing.T) {
	player, err := audio.NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	player.Notifications = make(chan audio.PlaybackNotification, 2)
	playerCtx, playerCancel := context.WithCancel(context.Background())
	p := &GuildPlayer{
		GuildID:              "listener-reset-test",
		Player:               player,
		Loader:               audio.NewLoader(),
		Queue:                &GuildQueue{notifications: make(chan QueueEvent, 8)},
		playbackState:        newPlaybackState(),
		idleCheckStop:        make(chan struct{}),
		queueListenerStop:    make(chan struct{}),
		playbackListenerStop: make(chan struct{}),
		loadListenerStop:     make(chan struct{}),
		playerCtx:            playerCtx,
		playerCancel:         playerCancel,
		SongHistory:          NewSongHistory(4),
		resetFollowup:        func(*GuildQueueItemInteraction, string) {},
	}
	defer playerCancel()
	p.playbackState.SetCurrent(SongInfo{Title: "before reset", VideoID: "old"})

	firstReceived := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	processed := make(chan audio.PlaybackNotification, 4)
	p.playbackEventReceived = func(event audio.PlaybackNotification) {
		if event.PlaybackEpoch == 0 && event.Event == audio.PlaybackStopped {
			select {
			case <-firstReceived:
			default:
				close(firstReceived)
				<-releaseFirst
			}
		}
	}
	p.playbackEventProcessed = func(event audio.PlaybackNotification) { processed <- event }
	p.listenForPlaybackEvents()
	p.listenForPlaybackEvents()
	listenerDone := p.playbackListenerDone
	listenerStop := p.playbackListenerStop
	defer func() {
		release()
		if p.playerCancel != nil {
			p.playerCancel()
		}
		close(p.idleCheckStop)
		close(p.queueListenerStop)
		close(p.loadListenerStop)
		if p.ttsWatcherStop != nil {
			close(p.ttsWatcherStop)
		}
		close(listenerStop)
		select {
		case <-listenerDone:
		case <-time.After(time.Second):
			t.Error("process-lifetime playback listener did not stop during test teardown")
		}
	}()

	player.Notifications <- audio.PlaybackNotification{Event: audio.PlaybackStopped, PlaybackEpoch: 0}
	select {
	case <-firstReceived:
	case <-time.After(time.Second):
		t.Fatal("listener did not dequeue the first playback event")
	}

	// The listener is paused after receive but before event acceptance. Fill its
	// bounded input, then reset twice while old epoch notifications are pending.
	player.Notifications <- audio.PlaybackNotification{Event: audio.PlaybackStopped, PlaybackEpoch: 0}
	player.Notifications <- audio.PlaybackNotification{Event: audio.PlaybackStopped, PlaybackEpoch: 0}
	if got := len(player.Notifications); got != cap(player.Notifications) {
		t.Fatalf("notification backlog length = %d, want full buffer %d", got, cap(player.Notifications))
	}
	oldEpochCtx, cancelOldEpoch := p.contextForPlaybackEpoch(context.Background())
	defer cancelOldEpoch()

	for i := 0; i < 2; i++ {
		oldIdle, oldQueue, oldLoad := p.idleCheckStop, p.queueListenerStop, p.loadListenerStop
		p.Reset(context.Background(), &GuildQueueItemInteraction{})
		// Reset-scoped workers are outside this slice. Ensure each old worker
		// exits even if its best-effort nonblocking stop send raced startup.
		close(oldIdle)
		close(oldQueue)
		close(oldLoad)
	}

	if got := p.playbackEpoch.Load(); got != 2 {
		t.Fatalf("playback epoch after two resets = %d, want 2", got)
	}
	if p.playbackListenerDone != listenerDone || p.playbackListenerStop != listenerStop {
		t.Fatal("Reset replaced the process-lifetime playback listener or its teardown channel")
	}
	select {
	case <-oldEpochCtx.Done():
	default:
		t.Fatal("Reset did not cancel the old playback epoch context")
	}
	if got := len(player.Notifications); got != cap(player.Notifications) {
		t.Fatalf("Reset or listener restart consumed backlog while the sole consumer was blocked: len=%d", got)
	}
	blockedSend := make(chan bool, 1)
	go func() {
		select {
		case player.Notifications <- audio.PlaybackNotification{Event: audio.PlaybackStopped, PlaybackEpoch: 0}:
			blockedSend <- true
		case <-oldEpochCtx.Done():
			blockedSend <- false
		}
	}()
	select {
	case sent := <-blockedSend:
		if sent {
			t.Fatal("stale notification producer sent into a saturated post-reset buffer")
		}
	case <-time.After(time.Second):
		t.Fatal("old-epoch notification producer was not released by Reset cancellation")
	}
	p.playbackRecovering.Store(false) // model a successful post-reset voice join
	p.playbackState.SetCurrent(SongInfo{Title: "after reset", VideoID: "new"})
	p.listenForPlaybackEvents()
	if got := p.playbackState.Current(); got == nil || got.Title != "after reset" {
		t.Fatalf("a second playback consumer processed while the first was blocked: Current=%+v", got)
	}

	release()
	for i := 0; i < 3; i++ {
		select {
		case <-processed:
		case <-time.After(time.Second):
			t.Fatalf("listener processed only %d of 3 stale queued events", i)
		}
	}
	if got := p.playbackState.Current(); got == nil || got.Title != "after reset" {
		t.Fatalf("stale pre-reset PlaybackStopped changed post-reset Current: %+v", got)
	}
	player.Notifications <- audio.PlaybackNotification{Event: audio.PlaybackStopped, PlaybackEpoch: 2}
	select {
	case <-processed:
	case <-time.After(time.Second):
		t.Fatal("process-lifetime playback listener did not consume a fresh-epoch event")
	}
	if got := p.playbackState.Current(); got != nil {
		t.Fatalf("fresh current-epoch PlaybackStopped was not applied: %+v", got)
	}
}
