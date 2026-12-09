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
		loadListenerDone:     make(chan struct{}),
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
	p.listenForLoadEvents()
	p.listenForLoadEvents()
	listenerDone := p.playbackListenerDone
	listenerStop := p.playbackListenerStop
	loadListenerDone := p.loadListenerDone
	loadListenerStop := p.loadListenerStop
	defer func() {
		release()
		if p.playerCancel != nil {
			p.playerCancel()
		}
		close(p.idleCheckStop)
		close(p.queueListenerStop)
		close(loadListenerStop)
		if p.ttsWatcherStop != nil {
			close(p.ttsWatcherStop)
		}
		close(listenerStop)
		select {
		case <-listenerDone:
		case <-time.After(time.Second):
			t.Error("process-lifetime playback listener did not stop during test teardown")
		}
		select {
		case <-loadListenerDone:
		case <-time.After(time.Second):
			t.Error("process-lifetime load listener did not stop during test teardown")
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
		oldQueue := p.queueListenerStop
		p.Reset(context.Background(), &GuildQueueItemInteraction{})
		// Reset-scoped workers are outside this slice. Ensure each old worker
		// exits even if its best-effort nonblocking stop send raced startup.
		// Reset owns the idle-checker stop channel; closing it here can race
		// with Reset implementations that close the captured channel directly.
		close(oldQueue)
	}
	p.listenForLoadEvents()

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

func TestLoadListenerStaysSingleAcrossResetAndPreservesBacklog(t *testing.T) {
	loader := &audio.Loader{Notifications: make(chan audio.PlaybackNotification, 2)}
	playerCtx, playerCancel := context.WithCancel(context.Background())
	oldItem := &GuildQueueItem{Context: context.Background()}
	p := &GuildPlayer{
		GuildID:           "load-listener-reset-test",
		Loader:            loader,
		Queue:             &GuildQueue{Items: []*GuildQueueItem{oldItem}, notifications: make(chan QueueEvent, 8)},
		playbackState:     newPlaybackState(),
		idleCheckStop:     make(chan struct{}),
		queueListenerStop: make(chan struct{}),
		loadListenerStop:  make(chan struct{}),
		loadListenerDone:  make(chan struct{}),
		playerCtx:         playerCtx,
		playerCancel:      playerCancel,
		SongHistory:       NewSongHistory(4),
		resetFollowup:     func(*GuildQueueItemInteraction, string) {},
	}
	p.playbackLoads = map[uint64]*GuildQueueItem{1: oldItem}
	p.playbackItemLoads = map[*GuildQueueItem]uint64{oldItem: 1}

	firstDequeued := make(chan struct{})
	releaseFirst := make(chan struct{})
	dequeued := make(chan audio.PlaybackNotification, 8)
	var firstOnce sync.Once
	p.loadEventReceived = func(event audio.PlaybackNotification) {
		dequeued <- event
		if event.LoadRequestID == 1 && event.PlaybackEpoch == 0 {
			firstOnce.Do(func() {
				close(firstDequeued)
				<-releaseFirst
			})
		}
	}
	p.listenForLoadEvents()
	p.listenForLoadEvents()
	listenerDone := p.loadListenerDone
	listenerStop := p.loadListenerStop

	var releaseOnce, stopOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	stop := func() { stopOnce.Do(func() { close(listenerStop) }) }
	defer func() {
		// Reset-scoped workers may be in their select when the stop send races;
		// close the captured channels as a final teardown signal.
		playerCancel()
		p.playerCancel()
		release()
		close(p.idleCheckStop)
		close(p.queueListenerStop)
		stop()
		select {
		case <-listenerDone:
		case <-time.After(time.Second):
			t.Error("process-lifetime load listener did not stop during test teardown")
		}
		if p.ttsWatcherStop != nil {
			close(p.ttsWatcherStop)
		}
	}()

	oldEpoch := uint64(0)
	oldVideoID := "old-load"
	oldLoadResult := &audio.LoadResult{PlaybackEpoch: oldEpoch, LoadRequestID: 1, VideoID: oldVideoID, Title: "stale"}
	loader.Notifications <- audio.PlaybackNotification{
		Event:         audio.PlaybackLoaded,
		PlaybackEpoch: oldEpoch,
		LoadRequestID: 1,
		VideoID:       &oldVideoID,
		LoadResult:    oldLoadResult,
	}
	select {
	case <-firstDequeued:
	case <-time.After(time.Second):
		t.Fatal("load listener did not dequeue and pause on the first old-epoch event")
	}
	if got := <-dequeued; got.LoadRequestID != 1 {
		t.Fatalf("first dequeued request = %d, want 1", got.LoadRequestID)
	}

	for id := uint64(2); id <= 3; id++ {
		videoID := "old-backlog"
		loader.Notifications <- audio.PlaybackNotification{
			Event:         audio.PlaybackLoading,
			PlaybackEpoch: oldEpoch,
			LoadRequestID: id,
			VideoID:       &videoID,
		}
	}
	if got, want := len(loader.Notifications), cap(loader.Notifications); got != want {
		t.Fatalf("loader backlog length = %d, want full buffer %d", got, want)
	}

	oldEpochCtx, cancelOldEpoch := p.contextForPlaybackEpoch(context.Background())
	defer cancelOldEpoch()
	for i := 0; i < 2; i++ {
		oldIdle, oldQueue := p.idleCheckStop, p.queueListenerStop
		p.Reset(context.Background(), &GuildQueueItemInteraction{})
		close(oldIdle)
		close(oldQueue)
		// The listener start API is intentionally idempotent across reset.
		p.listenForLoadEvents()
	}
	if got := p.playbackEpoch.Load(); got != 2 {
		t.Fatalf("playback epoch after two resets = %d, want 2", got)
	}
	if p.loadListenerDone != listenerDone || p.loadListenerStop != listenerStop {
		t.Fatal("Reset replaced the process-lifetime load listener or its teardown channel")
	}
	select {
	case <-oldEpochCtx.Done():
	default:
		t.Fatal("Reset did not cancel the old load epoch context")
	}
	if got, want := len(loader.Notifications), cap(loader.Notifications); got != want {
		t.Fatalf("Reset or listener restart drained backlog while the sole consumer was paused: len=%d, want %d", got, want)
	}
	select {
	case extra := <-dequeued:
		t.Fatalf("another load consumer dequeued request %d while the first was paused", extra.LoadRequestID)
	case <-time.After(250 * time.Millisecond):
	}

	// Re-admit the old request/item in the test fixture so the epoch fence is the
	// only reason its matching PlaybackLoaded payload cannot attach. Without the
	// epoch predicate, acceptTaggedLoad would find this request and queue item.
	p.playbackRecovering.Store(false)
	p.playbackState.SetCurrent(SongInfo{Title: "after reset", VideoID: "current"})
	freshItem := &GuildQueueItem{Context: context.Background()}
	p.Queue.Mutex.Lock()
	p.Queue.Items = []*GuildQueueItem{oldItem, freshItem}
	p.Queue.Mutex.Unlock()
	p.playbackLoadsMu.Lock()
	p.playbackLoads = map[uint64]*GuildQueueItem{1: oldItem, 4: freshItem}
	p.playbackItemLoads = map[*GuildQueueItem]uint64{oldItem: 1, freshItem: 4}
	p.playbackLoadsMu.Unlock()
	oldItem.LoadResult = nil
	release()

	for id := uint64(2); id <= 3; id++ {
		select {
		case got := <-dequeued:
			if got.LoadRequestID != id {
				t.Fatalf("stale backlog dequeue request = %d, want %d", got.LoadRequestID, id)
			}
		case <-time.After(time.Second):
			t.Fatalf("single load listener did not dequeue stale backlog request %d", id)
		}
	}
	if oldItem.LoadResult != nil {
		t.Fatalf("stale registered PlaybackLoaded result attached after reset: %+v", oldItem.LoadResult)
	}
	if got := p.playbackState.Current(); got == nil || got.VideoID != "current" {
		t.Fatalf("stale pre-reset load notifications changed playback state: %+v", got)
	}

	loadResult := &audio.LoadResult{PlaybackEpoch: 2, LoadRequestID: 4, VideoID: "fresh-load", Title: "fresh"}
	freshVideoID := "fresh-load"
	loader.Notifications <- audio.PlaybackNotification{
		Event:         audio.PlaybackLoaded,
		PlaybackEpoch: 2,
		LoadRequestID: 4,
		VideoID:       &freshVideoID,
		LoadResult:    loadResult,
	}
	// The next notification's dequeue is an ordered barrier: the preceding
	// PlaybackLoaded event has completed acceptance before this hook can run.
	loader.Notifications <- audio.PlaybackNotification{
		Event:         audio.PlaybackLoading,
		PlaybackEpoch: 2,
		LoadRequestID: 999,
	}
	select {
	case got := <-dequeued:
		if got.LoadRequestID != 4 || got.Event != audio.PlaybackLoaded {
			t.Fatalf("fresh loaded event dequeue = request %d event %s, want request 4 PlaybackLoaded", got.LoadRequestID, got.Event)
		}
	case <-time.After(time.Second):
		t.Fatal("single load listener did not dequeue the fresh-epoch event")
	}
	select {
	case got := <-dequeued:
		if got.LoadRequestID != 999 {
			t.Fatalf("ordered load-event barrier request = %d, want sentinel 999", got.LoadRequestID)
		}
	case <-time.After(time.Second):
		t.Fatal("load listener did not reach the post-load ordering barrier")
	}
	if freshItem.LoadResult != loadResult {
		t.Fatalf("fresh-epoch load result was not applied: got %+v, want %+v", freshItem.LoadResult, loadResult)
	}
}
