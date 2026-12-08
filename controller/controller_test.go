package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"beatbot/audio"
	"beatbot/config"
	"beatbot/discord"
	"beatbot/youtube"

	"github.com/bwmarrin/discordgo"
)

// TestMain initializes the global config.Config once before any test runs.
// generateAndUpdateCommentary (reached by the now-playing card tests) reads
// config.Config.Gemini.Enabled; leaving it nil panics, and initializing it
// per-test raced with leaked goroutines from earlier tests still reading it
// concurrently. A single init here, before any test (and therefore before
// any goroutine it spawns) exists, avoids both.
func TestMain(m *testing.M) {
	config.NewConfig()
	os.Exit(m.Run())
}

func TestSongHistory(t *testing.T) {
	sh := NewSongHistory(3)

	entries := []SongHistoryEntry{
		{VideoID: "1", Title: "Song 1"},
		{VideoID: "2", Title: "Song 2"},
		{VideoID: "3", Title: "Song 3"},
		{VideoID: "4", Title: "Song 4"}, // This should cause wrap-around
	}

	for i, e := range entries {
		sh.Add(e)
		t.Run(fmt.Sprintf("AfterAdd%d", i+1), func(t *testing.T) {
			expectedLen := min(3, i+1)
			if got := sh.Len(); got != expectedLen {
				t.Errorf("Len() = %d, want %d", got, expectedLen)
			}
		})
	}

	// Test GetRecent
	recent := sh.GetRecent(2)
	if len(recent) != 2 || recent[0].VideoID != "3" || recent[1].VideoID != "4" {
		t.Errorf("GetRecent(2) = %v, want last 2: 3,4", recent)
	}

	recentAll := sh.GetRecent(10) // more than size
	if len(recentAll) != 3 {
		t.Errorf("GetRecent(10) len=%d, want 3", len(recentAll))
	}

	// Test GetAllVideoIDs
	ids := sh.GetAllVideoIDs()
	expectedIDs := map[string]bool{"2": true, "3": true, "4": true}
	if len(ids) != 3 || !ids["2"] || !ids["3"] || !ids["4"] {
		t.Errorf("GetAllVideoIDs() = %v, want %v", ids, expectedIDs)
	}
}

func TestGuildPlayerIsEmpty(t *testing.T) {
	player := &GuildPlayer{
		Queue: &GuildQueue{},
	}

	if !player.IsEmpty() {
		t.Error("expected empty queue")
	}

	player.Queue.Items = append(player.Queue.Items, &GuildQueueItem{})

	if player.IsEmpty() {
		t.Error("expected non-empty queue")
	}

	// Test race condition mentally: lock protects
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			player.IsEmpty()
		}()
	}
	wg.Wait()
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// --- Wave 1 concurrency tests ---

// TestSpeakOnVCNilSafe verifies that speakOnVC does not panic when
// VoiceConnection is nil. This is the primary safety property of the helper.
func TestSpeakOnVCNilSafe(t *testing.T) {
	p := &GuildPlayer{}
	// Must not panic — recovery sets VoiceConnection=nil before reconnect
	p.speakOnVC(true)
	p.speakOnVC(false)
}

// TestCurrentItemConcurrentAccess is a race-detector test that hammers
// CurrentItem reads and writes from multiple goroutines to verify
// currentItemMutex correctly serializes access.
// Run with: go test -race ./controller/...
func TestCurrentItemConcurrentAccess(t *testing.T) {
	p := &GuildPlayer{
		Queue: &GuildQueue{},
	}

	item := &GuildQueueItem{Video: youtube.VideoResponse{Title: "test song"}}

	var wg sync.WaitGroup
	const goroutines = 100

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 3 {
			case 0:
				// write (PlaybackStarted path)
				p.currentItemMutex.Lock()
				p.CurrentItem = item
				p.currentItemMutex.Unlock()
			case 1:
				// write nil (PlaybackCompleted path)
				p.currentItemMutex.Lock()
				p.CurrentItem = nil
				p.currentItemMutex.Unlock()
			case 2:
				// read (recovery path)
				p.currentItemMutex.RLock()
				_ = p.CurrentItem
				p.currentItemMutex.RUnlock()
			}
		}(i)
	}
	wg.Wait()
}

// TestRecoveryRequeueFreshItem verifies the recovery re-queue logic:
// when savedItem != nil, a fresh GuildQueueItem with nil LoadResult and
// Stream is prepended to the front of the queue, and an EventAdd notification
// is sent through the queue's notifications channel (same as AddToQueue).
func TestRecoveryRequeueFreshItem(t *testing.T) {
	p := &GuildPlayer{
		Queue: &GuildQueue{
			Items: []*GuildQueueItem{
				{Video: youtube.VideoResponse{Title: "next song"}},
			},
			notifications: make(chan QueueEvent, 100),
		},
	}

	savedItem := &GuildQueueItem{
		Video: youtube.VideoResponse{Title: "interrupted song", VideoID: "abc123"},
		// LoadResult intentionally non-nil to simulate a partially consumed pipe
	}

	// Simulate the re-queue logic from attemptVoiceRecovery
	freshItem := &GuildQueueItem{
		Video:       savedItem.Video,
		LoadResult:  nil,
		Stream:      nil,
		streamReady: make(chan struct{}),
	}
	p.Queue.Mutex.Lock()
	p.Queue.Items = append([]*GuildQueueItem{freshItem}, p.Queue.Items...)
	p.Queue.Mutex.Unlock()

	// Send event notification (new behavior)
	select {
	case p.Queue.notifications <- QueueEvent{Type: EventAdd, Item: freshItem}:
	default:
		t.Fatal("failed to send queue notification")
	}

	// Verify queue state
	if len(p.Queue.Items) != 2 {
		t.Fatalf("expected 2 items after requeue, got %d", len(p.Queue.Items))
	}

	front := p.Queue.Items[0]
	if front.Video.Title != "interrupted song" {
		t.Errorf("front item title = %q, want %q", front.Video.Title, "interrupted song")
	}
	if front.LoadResult != nil {
		t.Error("freshItem.LoadResult must be nil to force a clean reload")
	}
	if front.Stream != nil {
		t.Error("freshItem.Stream must be nil")
	}

	// Verify event was sent
	select {
	case event := <-p.Queue.notifications:
		if event.Type != EventAdd {
			t.Errorf("event type = %q, want %q", event.Type, EventAdd)
		}
		if event.Item.Video.Title != "interrupted song" {
			t.Errorf("event item title = %q, want %q", event.Item.Video.Title, "interrupted song")
		}
	default:
		t.Error("expected EventAdd notification in queue channel")
	}

	second := p.Queue.Items[1]
	if second.Video.Title != "next song" {
		t.Errorf("second item title = %q, want %q", second.Video.Title, "next song")
	}
}

// TestRecoveryNoRequeueWhenNoCurrentItem verifies that recovery does not
// re-queue anything when savedItem is nil (song ended naturally before drop).
func TestRecoveryNoRequeueWhenNoCurrentItem(t *testing.T) {
	p := &GuildPlayer{
		Queue: &GuildQueue{
			Items: []*GuildQueueItem{
				{Video: youtube.VideoResponse{Title: "queued song"}},
			},
		},
	}

	// savedItem is nil — song completed naturally before recovery ran
	var savedItem *GuildQueueItem

	initialLen := len(p.Queue.Items)

	if savedItem != nil {
		// This block should NOT execute
		freshItem := &GuildQueueItem{Video: savedItem.Video}
		p.Queue.Mutex.Lock()
		p.Queue.Items = append([]*GuildQueueItem{freshItem}, p.Queue.Items...)
		p.Queue.Mutex.Unlock()
	}

	if len(p.Queue.Items) != initialLen {
		t.Errorf("queue length changed from %d to %d — should not requeue when savedItem is nil",
			initialLen, len(p.Queue.Items))
	}
}

// --- Wave 3 concurrency tests ---

// TestListenerStopChannelsInitialized verifies that all three listener stop
// channels are non-nil on a fresh GuildPlayer so listenFor*Events() goroutines
// don't panic on a nil channel select.
func TestListenerStopChannelsInitialized(t *testing.T) {
	p := &GuildPlayer{
		Queue:                &GuildQueue{},
		queueListenerStop:    make(chan struct{}),
		playbackListenerStop: make(chan struct{}),
		loadListenerStop:     make(chan struct{}),
	}
	if p.queueListenerStop == nil {
		t.Error("queueListenerStop must not be nil")
	}
	if p.playbackListenerStop == nil {
		t.Error("playbackListenerStop must not be nil")
	}
	if p.loadListenerStop == nil {
		t.Error("loadListenerStop must not be nil")
	}
}

func TestVoiceRecoveryTeardownRejectsConcurrentMonitorAdmissions(t *testing.T) {
	p := &GuildPlayer{}
	p.configureVoiceRecovery(3)
	p.invalidateVoiceRecovery() // Reset, idle cleanup, and user joins all do this first.

	var admitted int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok := p.beginVoiceRecovery(); ok {
				mu.Lock()
				admitted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if admitted != 0 {
		t.Fatalf("recovery admissions during teardown = %d, want 0", admitted)
	}
}

func TestCancelledRecoveryCannotDisconnectNewUserConnection(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	newUserVC := &discordgo.VoiceConnection{}
	p := &GuildPlayer{
		Queue:           &GuildQueue{notifications: make(chan QueueEvent, 1)},
		VoiceChannelID:  &channelID,
		VoiceConnection: oldVC,
	}
	p.configureVoiceRecovery(3)
	ctx, ok := p.beginVoiceRecovery()
	if !ok {
		t.Fatal("expected recovery admission")
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	p.voiceRecoveryBeforeDetach = func() {
		close(entered)
		<-release
	}
	var disconnected []*discordgo.VoiceConnection
	p.voiceRecoveryDisconnect = func(vc *discordgo.VoiceConnection) error {
		disconnected = append(disconnected, vc)
		return nil
	}

	done := make(chan struct{})
	go func() {
		p.runVoiceRecovery(ctx)
		close(done)
	}()
	<-entered
	p.invalidateVoiceRecovery()
	p.VoiceChannelMutex.Lock()
	p.VoiceConnection = newUserVC
	p.VoiceChannelMutex.Unlock()
	close(release)
	<-done

	if got := p.GetVoiceConnection(); got != newUserVC {
		t.Fatal("stale recovery replaced or disconnected the new user connection")
	}
	if len(disconnected) != 0 {
		t.Fatalf("stale recovery disconnected %d connection(s), want none", len(disconnected))
	}
}

func TestCancelledRecoveryCannotPublishRequeueOrNotify(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	recoveredVC := &discordgo.VoiceConnection{}
	savedItem := &GuildQueueItem{Video: youtube.VideoResponse{Title: "interrupted", VideoID: "song"}}
	p := &GuildPlayer{
		Queue:           &GuildQueue{notifications: make(chan QueueEvent, 1)},
		VoiceChannelID:  &channelID,
		VoiceConnection: oldVC,
		CurrentItem:     savedItem,
	}
	p.configureVoiceRecovery(3)
	ctx, ok := p.beginVoiceRecovery()
	if !ok {
		t.Fatal("expected recovery admission")
	}

	joinStarted := make(chan struct{})
	releaseJoin := make(chan struct{})
	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) {
		close(joinStarted)
		<-releaseJoin
		return recoveredVC, nil
	}
	disconnected := make(chan *discordgo.VoiceConnection, 2)
	p.voiceRecoveryDisconnect = func(vc *discordgo.VoiceConnection) error {
		disconnected <- vc
		return nil
	}
	notified := make(chan string, 1)
	p.voiceRecoveryMessage = func(message string) { notified <- message }
	p.SetLastTextChannelID("text-channel")

	done := make(chan struct{})
	go func() {
		p.runVoiceRecovery(ctx)
		close(done)
	}()
	<-joinStarted
	p.invalidateVoiceRecovery()
	close(releaseJoin)
	<-done

	p.VoiceChannelMutex.RLock()
	publishedVC := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if publishedVC != nil {
		t.Fatal("cancelled recovery published a voice connection")
	}
	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("cancelled recovery requeued %d item(s), want none", len(got))
	}
	select {
	case message := <-notified:
		t.Fatalf("cancelled recovery notified %q", message)
	default:
	}
	disconnectedSet := make(map[*discordgo.VoiceConnection]bool, 2)
	for range 2 {
		select {
		case vc := <-disconnected:
			disconnectedSet[vc] = true
		default:
			t.Fatal("cancelled recovery did not clean up both detached connections")
		}
	}
	if !disconnectedSet[oldVC] || !disconnectedSet[recoveredVC] {
		t.Fatal("cancelled recovery leaked an old or recovered voice connection")
	}
}

func TestCancelledRecoveryAfterDetachDoesNotBeginJoin(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	p := &GuildPlayer{
		Queue:           &GuildQueue{notifications: make(chan QueueEvent, 1)},
		VoiceChannelID:  &channelID,
		VoiceConnection: oldVC,
	}
	p.configureVoiceRecovery(3)
	ctx, ok := p.beginVoiceRecovery()
	if !ok {
		t.Fatal("expected recovery admission")
	}

	disconnectStarted := make(chan struct{})
	releaseDisconnect := make(chan struct{})
	joinStarted := make(chan struct{})
	disconnected := make(chan *discordgo.VoiceConnection, 1)
	p.voiceRecoveryDisconnect = func(vc *discordgo.VoiceConnection) error {
		disconnected <- vc
		close(disconnectStarted)
		<-releaseDisconnect
		return nil
	}
	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) {
		close(joinStarted)
		return &discordgo.VoiceConnection{}, nil
	}

	done := make(chan struct{})
	go func() {
		p.runVoiceRecovery(ctx)
		close(done)
	}()
	<-disconnectStarted
	p.invalidateVoiceRecovery()
	close(releaseDisconnect)
	<-done

	select {
	case <-joinStarted:
		t.Fatal("cancelled recovery began a new voice join after stale disconnect")
	default:
	}
	select {
	case vc := <-disconnected:
		if vc != oldVC {
			t.Fatal("recovery disconnected an unexpected connection")
		}
	default:
		t.Fatal("recovery did not disconnect the detached stale connection")
	}
	p.VoiceChannelMutex.RLock()
	publishedVC := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if publishedVC != nil {
		t.Fatal("cancelled recovery published a voice connection")
	}
}

func TestVoiceMonitorStopIsConcurrentSafe(t *testing.T) {
	p := &GuildPlayer{}
	p.startVoiceConnectionMonitor()

	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.stopVoiceConnectionMonitor()
		}()
	}
	wg.Wait()
}

func TestVoiceConnectionCleanupUsesVoiceChannelMutex(t *testing.T) {
	channelID := "voice-channel"
	p := &GuildPlayer{VoiceChannelID: &channelID}

	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.disconnectVoiceConnection(true)
			_ = p.GetVoiceChannelID()
		}()
	}
	wg.Wait()

	if p.GetVoiceChannelID() != nil {
		t.Fatal("voice cleanup must clear the voice channel ID")
	}
}

// TestListenerStopChannelExits verifies that sending to a stop channel causes
// the listener goroutine to exit. This guards against nil-channel panics and
// confirms the stop mechanism actually works.
func TestListenerStopChannelExits(t *testing.T) {
	notifications := make(chan QueueEvent, 10)
	p := &GuildPlayer{
		Queue: &GuildQueue{
			notifications: notifications,
		},
		queueListenerStop: make(chan struct{}),
	}
	p.Queue.Listening = true

	exited := make(chan struct{})
	go func() {
		for {
			select {
			case _, ok := <-p.Queue.notifications:
				if !ok {
					close(exited)
					return
				}
			case <-p.queueListenerStop:
				close(exited)
				return
			}
		}
	}()

	// Signal stop
	p.queueListenerStop <- struct{}{}

	select {
	case <-exited:
		// goroutine exited cleanly
	case <-time.After(500 * time.Millisecond):
		t.Fatal("listener goroutine did not exit after stop signal")
	}
}

// TestPlaybackStateConcurrent is a race-detector test that concurrently
// reads and writes PlaybackState, verifying there are no data races.
// Run with: go test -race ./controller/...
func TestPlaybackStateConcurrent(t *testing.T) {
	ps := newPlaybackState()

	var wg sync.WaitGroup
	const goroutines = 100

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 4 {
			case 0:
				ps.SetCurrent(SongInfo{Title: "test song", VideoID: "1"})
			case 1:
				ps.ClearCurrent()
			case 2:
				ps.SetNext(&SongInfo{Title: "next song", VideoID: "2"})
			case 3:
				_ = ps.Current()
				_ = ps.Next()
			}
		}(i)
	}
	wg.Wait()
}

// TestListenForPlaybackEventsHandlesPlaybackErrorWithoutVideoID verifies that
// a late playback error without a VideoID cannot crash the guild listener.
func TestListenForPlaybackEventsHandlesPlaybackErrorWithoutVideoID(t *testing.T) {
	p := &GuildPlayer{
		GuildID:              "test-guild",
		Player:               &audio.Player{Notifications: make(chan audio.PlaybackNotification, 1)},
		Queue:                &GuildQueue{},
		playbackState:        newPlaybackState(),
		playbackListenerStop: make(chan struct{}),
	}
	p.playbackState.SetCurrent(SongInfo{Title: "current song", VideoID: "current-video"})

	p.listenForPlaybackEvents()
	defer close(p.playbackListenerStop)

	p.Player.Notifications <- audio.PlaybackNotification{Event: audio.PlaybackError}

	deadline := time.NewTimer(500 * time.Millisecond)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for p.playbackState.Current() != nil {
		select {
		case <-deadline.C:
			t.Fatal("playback error without a VideoID was not handled")
		case <-ticker.C:
		}
	}
}

// TestListenForPlaybackEventsHandlesPlaybackErrorWithNilInteraction verifies
// that a playback error for a loop-created queue item still advances playback
// when there is no interaction available to update.
func TestListenForPlaybackEventsHandlesPlaybackErrorWithNilInteraction(t *testing.T) {
	videoID := "loop-created-video"
	p := &GuildPlayer{
		GuildID: "test-guild",
		Player:  &audio.Player{Notifications: make(chan audio.PlaybackNotification, 1)},
		Queue: &GuildQueue{Items: []*GuildQueueItem{{
			Video:       youtube.VideoResponse{VideoID: videoID, Title: "loop-created song"},
			LoadResult:  &audio.LoadResult{Title: "loop-created song"},
			streamReady: make(chan struct{}),
		}}},
		playbackState:        newPlaybackState(),
		playbackListenerStop: make(chan struct{}),
	}
	p.playbackState.SetCurrent(SongInfo{Title: "loop-created song", VideoID: videoID})

	p.listenForPlaybackEvents()
	defer close(p.playbackListenerStop)
	close(p.Queue.Items[0].streamReady)

	p.Player.Notifications <- audio.PlaybackNotification{Event: audio.PlaybackError, VideoID: &videoID}

	deadline := time.NewTimer(500 * time.Millisecond)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for p.playbackState.Current() != nil {
		select {
		case <-deadline.C:
			t.Fatal("playback error with nil interaction was not handled")
		case <-ticker.C:
		}
	}
}

// TestResetReinitializesStopChannels verifies the contract that after Reset()
// all stop channels are non-nil and usable — i.e., ready for the next round
// of listenFor*Events() goroutines. We test this by checking we can send to
// the remade channels without blocking (buffered or receiver expected).
func TestResetReinitializesStopChannels(t *testing.T) {
	// Simulate the remake portion of Reset() without the full Discord machinery
	queueStop := make(chan struct{})
	playbackStop := make(chan struct{})
	loadStop := make(chan struct{})

	// Simulate stop signals (non-blocking)
	select {
	case queueStop <- struct{}{}:
	default:
	}
	select {
	case playbackStop <- struct{}{}:
	default:
	}
	select {
	case loadStop <- struct{}{}:
	default:
	}

	// Remake
	queueStop = make(chan struct{})
	playbackStop = make(chan struct{})
	loadStop = make(chan struct{})

	if queueStop == nil || playbackStop == nil || loadStop == nil {
		t.Error("remade stop channels must not be nil")
	}

	// Verify the remade channels are fresh (no stale signals)
	select {
	case <-queueStop:
		t.Error("remade queueStop should have no pending signal")
	default:
	}
	select {
	case <-playbackStop:
		t.Error("remade playbackStop should have no pending signal")
	default:
	}
	select {
	case <-loadStop:
		t.Error("remade loadStop should have no pending signal")
	default:
	}
}

// TestPlayNextNilStreamNoPanic verifies that playNext does not panic
// when WaitForStreamURL times out and Stream remains nil.
func TestPlayNextNilStreamNoPanic(t *testing.T) {
	player, err := audio.NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	p := &GuildPlayer{
		Queue: &GuildQueue{
			Items: []*GuildQueueItem{
				{
					Video:       youtube.VideoResponse{VideoID: "test", Title: "Test Song"},
					Stream:      nil,
					LoadResult:  nil,
					streamReady: make(chan struct{}),
					Interaction: &GuildQueueItemInteraction{
						InteractionToken: "test-token",
						AppID:            "test-app",
						UserID:           "test-user",
					},
				},
			},
		},
		Player: player,
		Loader: audio.NewLoader(),
	}

	// Close streamReady immediately but leave Stream nil —
	// simulates WaitForStreamURL returning false.
	close(p.Queue.Items[0].streamReady)

	// This must not panic (was SIGSEGV before fix)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("playNext panicked: %v", r)
		}
	}()

	p.playNext()
}

// TestVoiceMonitorSkipsRecoveryWhenPaused verifies that the voice monitor
// condition (IsPlaying && !IsPaused) correctly excludes paused players.
func TestVoiceMonitorSkipsRecoveryWhenPaused(t *testing.T) {
	p, err := audio.NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	// Simulate active playback: playing=true, paused=false
	p.SetPlaying(true)
	shouldRecover := p.IsPlaying() && !p.IsPaused()
	if !shouldRecover {
		t.Error("expected recovery when playing and not paused")
	}

	// Simulate paused playback: playing=true, paused=true
	p.SetPaused(true)
	shouldRecover = p.IsPlaying() && !p.IsPaused()
	if shouldRecover {
		t.Error("expected NO recovery when playing but paused")
	}

	// Simulate stopped: playing=false
	p.SetPlaying(false)
	p.SetPaused(false)
	shouldRecover = p.IsPlaying() && !p.IsPaused()
	if shouldRecover {
		t.Error("expected NO recovery when not playing")
	}
}

// --- Voice recovery / playback stall regression tests ---
//
// Incident: a voice disconnect while inline TTS was sending left the bot
// stuck silently. Two independent bugs compound into the stall:
//
//  1. safeSendOpus blocks forever on a full-but-not-closed OpusSend channel
//     (a disconnected-but-not-torn-down connection), so Stop() setting the
//     atomic flag never gets observed by a goroutine parked on that send.
//  2. Even once recovery successfully reconnects and re-queues the
//     interrupted song, playbackState.Current() is never cleared. The
//     "no song playing, start load job" gate in listenForLoadEvents checks
//     playbackState.Current() == nil, so the freshly re-queued item's Loaded
//     event is silently dropped and playback never restarts.

// TestSuccessfulVoiceRecoveryClearsCurrentSongForRestart verifies that once
// voice recovery successfully reconnects and re-queues the interrupted item,
// playbackState.Current() is cleared. Without this, the controller's
// shouldPlay gate (vc != nil && playbackState.Current() == nil &&
// !Player.IsPlaying()) stays false forever after the re-queued item loads,
// because Current still points at the song recovery just re-queued — the
// loaded event has no path to actually start playback again.
func TestSuccessfulVoiceRecoveryClearsCurrentSongForRestart(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	recoveredVC := &discordgo.VoiceConnection{}
	savedItem := &GuildQueueItem{Video: youtube.VideoResponse{Title: "interrupted", VideoID: "song"}}

	audioPlayer, err := audio.NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	audioPlayer.SetPlaying(true)

	p := &GuildPlayer{
		Queue:           &GuildQueue{notifications: make(chan QueueEvent, 1)},
		VoiceChannelID:  &channelID,
		VoiceConnection: oldVC,
		CurrentItem:     savedItem,
		Player:          audioPlayer,
		playbackState:   newPlaybackState(),
	}
	// The song recovery is about to re-queue was, by definition, already
	// marked as the current song (that's how it got interrupted mid-stream).
	p.playbackState.SetCurrent(SongInfo{Title: savedItem.Video.Title, VideoID: savedItem.Video.VideoID})

	p.configureVoiceRecovery(3)
	ctx, ok := p.beginVoiceRecovery()
	if !ok {
		t.Fatal("expected recovery admission")
	}
	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) {
		return recoveredVC, nil
	}
	p.voiceRecoveryDisconnect = func(*discordgo.VoiceConnection) error { return nil }

	p.runVoiceRecovery(ctx)

	p.VoiceChannelMutex.RLock()
	publishedVC := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if publishedVC != recoveredVC {
		t.Fatalf("expected recovered connection to be published, got %v", publishedVC)
	}
	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0].Video.VideoID != savedItem.Video.VideoID {
		t.Fatalf("expected interrupted song re-queued, got %v", got)
	}
	if current := p.playbackState.Current(); current != nil {
		t.Fatalf("playbackState.Current() = %+v, want nil after recovery re-queues the song — "+
			"otherwise the loaded event's shouldPlay gate never fires and playback stalls", current)
	}
}

// safeSendOpus's own bounded-cancellation regression tests live in
// audio/player_test.go (same package as the unexported function).

// --- Playback epoch / tagged-load regression tests ---
//
// Follow-up incident: recovery clears and requeues the interrupted song, but
// stale goroutines from the old connection (a delayed PlaybackStarted from
// the dead voice send, a load result for a buffer nobody wants anymore) kept
// mutating controller state after recovery had already moved on. Every
// playback/load event and every load request is now tagged with the epoch
// current when it was issued, and load requests are additionally tagged by
// queue-item identity (not VideoID) so a stale result for an old item can
// never attach itself to a fresh item that happens to be the same video.

// TestCommitVoiceRecoveryClearsStaleStateAndBumpsEpoch verifies that a
// successful recovery (a) bumps playbackEpoch so anything tagged with the
// old epoch is now stale, (b) clears playbackState.Current/Next,
// CurrentItem, and activePlaybackData so the requeued song's Loaded event
// can actually restart playback, (c) drops cached LoadResults on every
// queued item so a successor doesn't play audio buffered against the dead
// connection, and (d) clears playbackRecovering so new loads/plays are
// admitted again.
func TestCommitVoiceRecoveryClearsStaleStateAndBumpsEpoch(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	recoveredVC := &discordgo.VoiceConnection{}
	savedItem := &GuildQueueItem{Video: youtube.VideoResponse{Title: "interrupted", VideoID: "song"}}
	staleQueuedItem := &GuildQueueItem{Video: youtube.VideoResponse{Title: "up next", VideoID: "next"}, LoadResult: &audio.LoadResult{}}

	audioPlayer, err := audio.NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	p := &GuildPlayer{
		Queue: &GuildQueue{
			Items:         []*GuildQueueItem{staleQueuedItem},
			notifications: make(chan QueueEvent, 1),
		},
		VoiceChannelID:     &channelID,
		VoiceConnection:    oldVC,
		CurrentItem:        savedItem,
		Player:             audioPlayer,
		playbackState:      newPlaybackState(),
		activePlaybackData: &audio.LoadResult{VideoID: "song"},
	}
	p.playbackState.SetCurrent(SongInfo{Title: savedItem.Video.Title, VideoID: savedItem.Video.VideoID})
	p.playbackState.SetNext(&SongInfo{Title: staleQueuedItem.Video.Title, VideoID: staleQueuedItem.Video.VideoID})

	startEpoch := p.playbackEpoch.Load()

	p.configureVoiceRecovery(3)
	ctx, ok := p.beginVoiceRecovery()
	if !ok {
		t.Fatal("expected recovery admission")
	}
	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) { return recoveredVC, nil }
	p.voiceRecoveryDisconnect = func(*discordgo.VoiceConnection) error { return nil }

	p.runVoiceRecovery(ctx)

	if got := p.playbackEpoch.Load(); got != startEpoch+1 {
		t.Errorf("playbackEpoch = %d, want %d (recovery must invalidate the old epoch)", got, startEpoch+1)
	}
	if p.playbackRecovering.Load() {
		t.Error("playbackRecovering still true after a successful commit — new loads/plays stay blocked")
	}
	if current := p.playbackState.Current(); current != nil {
		t.Errorf("playbackState.Current() = %+v, want nil after commit", current)
	}
	if next := p.playbackState.Next(); next != nil {
		t.Errorf("playbackState.Next() = %+v, want nil after commit", next)
	}
	p.currentItemMutex.RLock()
	gotCurrentItem := p.CurrentItem
	p.currentItemMutex.RUnlock()
	if gotCurrentItem != nil {
		t.Errorf("CurrentItem = %+v, want nil after commit", gotCurrentItem)
	}
	if p.activePlaybackData != nil {
		t.Errorf("activePlaybackData = %+v, want nil after commit", p.activePlaybackData)
	}
	if staleQueuedItem.LoadResult != nil {
		t.Error("queued item's LoadResult was not cleared — a successor could play a buffer from the dead connection")
	}
	if got := p.GetQueueSnapshot(); len(got) != 2 || got[0].Video.VideoID != savedItem.Video.VideoID {
		t.Fatalf("expected the interrupted song re-queued at the front, got %v", got)
	}
}

// TestCommitVoiceRecoveryNilSavedItemReloadsSuccessor verifies that when
// recovery detaches with no interrupted CurrentItem (the song had already
// completed naturally before detach, so there is nothing to re-queue) a
// successor already sitting in the queue is still reloaded — commit must
// not just silently do nothing and leave a song stranded unplayed.
func TestCommitVoiceRecoveryNilSavedItemReloadsSuccessor(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	recoveredVC := &discordgo.VoiceConnection{}
	nextItem := &GuildQueueItem{
		Video:  youtube.VideoResponse{Title: "up next", VideoID: "next-video"},
		Stream: &youtube.YoutubeStream{StreamURL: "http://example.invalid/stream"},
	}

	p := &GuildPlayer{
		Queue:           &GuildQueue{Items: []*GuildQueueItem{nextItem}, notifications: make(chan QueueEvent, 1)},
		VoiceChannelID:  &channelID,
		VoiceConnection: oldVC,
		CurrentItem:     nil, // nothing was interrupted
		Loader:          audio.NewLoader(),
		playbackState:   newPlaybackState(),
	}
	p.configureVoiceRecovery(3)
	ctx, ok := p.beginVoiceRecovery()
	if !ok {
		t.Fatal("expected recovery admission")
	}
	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) { return recoveredVC, nil }
	p.voiceRecoveryDisconnect = func(*discordgo.VoiceConnection) error { return nil }

	p.runVoiceRecovery(ctx)

	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0].Video.VideoID != nextItem.Video.VideoID {
		t.Fatalf("expected the untouched successor still queued, got %v", got)
	}

	// commit's nil-savedItem branch schedules `go p.playNextForEpoch(...)`
	// asynchronously; poll for startTaggedLoad to register it rather than
	// asserting on a fixed sleep.
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		p.playbackLoadsMu.Lock()
		_, registered := p.playbackItemLoads[nextItem]
		p.playbackLoadsMu.Unlock()
		if registered {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("successor was never reloaded after a nil-savedItem commit — it would stay stranded unplayed")
		case <-ticker.C:
		}
	}
}

// TestCommitVoiceRecoveryRequeueFallsBackWhenNotificationBufferFull verifies
// that if the queue's notification channel is full at the moment recovery
// requeues the interrupted song, commit does not silently strand the
// replay — it must fall back to driving handleAdd directly so the item is
// still picked up.
func TestCommitVoiceRecoveryRequeueFallsBackWhenNotificationBufferFull(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	recoveredVC := &discordgo.VoiceConnection{}
	// Interaction is non-nil here deliberately: handleAdd's own error paths
	// dereference event.Item.Interaction without a nil check, so a nil
	// Interaction (as a loop- or radio-requeued song would legitimately have)
	// panics there on any GetVideoStream failure — a real, separate bug this
	// test does not want to also be exercising. Flagged to the controller
	// owner; out of scope for this test, which only targets the fallback
	// dispatch itself.
	savedItem := &GuildQueueItem{
		Video:       youtube.VideoResponse{Title: "interrupted", VideoID: "song"},
		Interaction: &GuildQueueItemInteraction{UserID: "u1", InteractionToken: "tok", AppID: "app"},
	}

	// Capacity 1, pre-filled, so the EventAdd send in commitVoiceRecovery
	// cannot possibly succeed and must take the fallback path.
	notifications := make(chan QueueEvent, 1)
	notifications <- QueueEvent{Type: EventAdd, Item: &GuildQueueItem{}}

	p := &GuildPlayer{
		Queue:           &GuildQueue{notifications: notifications},
		VoiceChannelID:  &channelID,
		VoiceConnection: oldVC,
		CurrentItem:     savedItem,
	}
	p.configureVoiceRecovery(3)
	ctx, ok := p.beginVoiceRecovery()
	if !ok {
		t.Fatal("expected recovery admission")
	}
	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) { return recoveredVC, nil }
	p.voiceRecoveryDisconnect = func(*discordgo.VoiceConnection) error { return nil }

	commitDone := make(chan struct{})
	go func() {
		p.runVoiceRecovery(ctx)
		close(commitDone)
	}()

	select {
	case <-commitDone:
		// good — a full notification buffer must not make commit block.
	case <-time.After(2 * time.Second):
		t.Fatal("runVoiceRecovery blocked with a full queue notification buffer instead of falling back")
	}

	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0].Video.VideoID != savedItem.Video.VideoID {
		t.Fatalf("expected the interrupted song requeued despite the full notification buffer, got %v", got)
	}
}

// TestRunVoiceRecoveryRetryPreservesCurrentItemAcrossDetach verifies that
// when a rejoin attempt fails and a retry re-detaches, the retry still finds
// the originally-interrupted CurrentItem (recovery only invalidates the
// epoch once, on the first detach of a sequence — a retry detach must not
// find CurrentItem already wiped out from under it).
func TestRunVoiceRecoveryRetryPreservesCurrentItemAcrossDetach(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	savedItem := &GuildQueueItem{Video: youtube.VideoResponse{Title: "interrupted", VideoID: "song"}}

	p := &GuildPlayer{
		Queue:           &GuildQueue{notifications: make(chan QueueEvent, 1)},
		VoiceChannelID:  &channelID,
		VoiceConnection: oldVC,
		CurrentItem:     savedItem,
	}
	p.configureVoiceRecovery(3)
	ctx, ok := p.beginVoiceRecovery()
	if !ok {
		t.Fatal("expected recovery admission")
	}

	// First attempt: detach succeeds (invalidates the epoch, sets
	// playbackRecovering), but the rejoin fails synchronously.
	p.voiceRecoveryDisconnect = func(*discordgo.VoiceConnection) error { return nil }
	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) {
		return nil, fmt.Errorf("join failed")
	}
	p.runVoiceRecovery(ctx)

	if !p.playbackRecovering.Load() {
		t.Fatal("expected playbackRecovering to still be true after a failed rejoin attempt")
	}
	epochAfterFirstDetach := p.playbackEpoch.Load()

	// Retry's detach: CurrentItem must still resolve to savedItem (it was
	// never cleared by the first failed attempt), and the epoch must not be
	// invalidated a second time just because this is a retry.
	savedAgain, channel, _, ok := p.detachVoiceForRecovery(ctx)
	if !ok {
		t.Fatal("expected retry detach to succeed while recovery is still owned")
	}
	if savedAgain == nil || savedAgain.Video.VideoID != savedItem.Video.VideoID {
		t.Fatalf("retry detach lost the interrupted item: got %v, want %v", savedAgain, savedItem)
	}
	if channel != channelID {
		t.Fatalf("retry detach channel = %q, want %q", channel, channelID)
	}
	if got := p.playbackEpoch.Load(); got != epochAfterFirstDetach {
		t.Errorf("epoch changed on retry detach (%d -> %d) — a retry must not invalidate a second time", epochAfterFirstDetach, got)
	}
}

// TestAcceptTaggedLoadRejectsStaleEpoch verifies a load result tagged with a
// superseded epoch is rejected outright, even though its LoadRequestID is
// still registered.
func TestAcceptTaggedLoadRejectsStaleEpoch(t *testing.T) {
	item := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "v1"}}
	p := &GuildPlayer{
		Queue:             &GuildQueue{Items: []*GuildQueueItem{item}},
		playbackLoads:     map[uint64]*GuildQueueItem{1: item},
		playbackItemLoads: map[*GuildQueueItem]uint64{item: 1},
	}
	p.playbackEpoch.Store(2)

	got, idx := p.acceptTaggedLoad(audio.PlaybackNotification{
		Event:         audio.PlaybackLoaded,
		LoadRequestID: 1,
		PlaybackEpoch: 1, // stale — current epoch is 2
		LoadResult:    &audio.LoadResult{LoadRequestID: 1, PlaybackEpoch: 1},
	})
	if got != nil || idx != -1 {
		t.Fatalf("acceptTaggedLoad accepted a stale-epoch result: item=%v idx=%d", got, idx)
	}
}

// TestAcceptTaggedLoadDistinguishesExactItemFromFreshSameVideoItem is the
// core "exact old request vs fresh same-video item" regression: after
// recovery requeues the same VideoID as a brand-new *GuildQueueItem, a
// stale request tagged for the OLD item must never resolve to the new one,
// even if both share a VideoID and even if (contrived) the old request's
// epoch still matched current. Identity (the load-request id -> item map),
// not VideoID, is what acceptTaggedLoad resolves against.
func TestAcceptTaggedLoadDistinguishesExactItemFromFreshSameVideoItem(t *testing.T) {
	oldItem := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "v1"}}
	freshItem := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "v1"}} // same video, different instance
	p := &GuildPlayer{
		// Only the fresh item is actually in the queue post-recovery.
		Queue:             &GuildQueue{Items: []*GuildQueueItem{freshItem}},
		playbackLoads:     map[uint64]*GuildQueueItem{1: oldItem, 2: freshItem},
		playbackItemLoads: map[*GuildQueueItem]uint64{oldItem: 1, freshItem: 2},
	}
	p.playbackEpoch.Store(7)

	// The old request, even granted a matching epoch, resolves to oldItem —
	// which is no longer in the queue, so it must be rejected.
	got, idx := p.acceptTaggedLoad(audio.PlaybackNotification{
		Event:         audio.PlaybackLoaded,
		LoadRequestID: 1,
		PlaybackEpoch: 7,
		LoadResult:    &audio.LoadResult{LoadRequestID: 1, PlaybackEpoch: 7},
	})
	if got != nil || idx != -1 {
		t.Fatalf("old request resolved to a live item: item=%v idx=%d — it must only ever resolve to oldItem, "+
			"which recovery already dropped from the queue", got, idx)
	}

	// The fresh request for the fresh item must still resolve correctly.
	got, idx = p.acceptTaggedLoad(audio.PlaybackNotification{
		Event:         audio.PlaybackLoaded,
		LoadRequestID: 2,
		PlaybackEpoch: 7,
		LoadResult:    &audio.LoadResult{LoadRequestID: 2, PlaybackEpoch: 7},
	})
	if got != freshItem || idx != 0 {
		t.Fatalf("fresh request did not resolve to freshItem: item=%v idx=%d", got, idx)
	}

	// A terminal event (non-Loading) consumes the registration: replaying it
	// must not resolve again.
	got, idx = p.acceptTaggedLoad(audio.PlaybackNotification{
		Event:         audio.PlaybackLoaded,
		LoadRequestID: 2,
		PlaybackEpoch: 7,
		LoadResult:    &audio.LoadResult{LoadRequestID: 2, PlaybackEpoch: 7},
	})
	if got != nil || idx != -1 {
		t.Fatalf("a consumed load request resolved a second time: item=%v idx=%d", got, idx)
	}
}

// TestAcceptTaggedLoadKeepsRegistrationForLoadingEvent verifies the
// intermediate PlaybackLoading event does not consume the registration —
// only a terminal event (Loaded/LoadError/LoadCanceled) does — so the
// eventual terminal event for the same request can still resolve.
func TestAcceptTaggedLoadKeepsRegistrationForLoadingEvent(t *testing.T) {
	item := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "v1"}}
	p := &GuildPlayer{
		Queue:             &GuildQueue{Items: []*GuildQueueItem{item}},
		playbackLoads:     map[uint64]*GuildQueueItem{1: item},
		playbackItemLoads: map[*GuildQueueItem]uint64{item: 1},
	}
	p.playbackEpoch.Store(3)

	got, idx := p.acceptTaggedLoad(audio.PlaybackNotification{
		Event:         audio.PlaybackLoading,
		LoadRequestID: 1,
		PlaybackEpoch: 3,
	})
	if got != item || idx != 0 {
		t.Fatalf("PlaybackLoading did not resolve: item=%v idx=%d", got, idx)
	}

	got, idx = p.acceptTaggedLoad(audio.PlaybackNotification{
		Event:         audio.PlaybackLoaded,
		LoadRequestID: 1,
		PlaybackEpoch: 3,
		LoadResult:    &audio.LoadResult{LoadRequestID: 1, PlaybackEpoch: 3},
	})
	if got != item || idx != 0 {
		t.Fatalf("terminal event after Loading did not resolve: item=%v idx=%d — "+
			"PlaybackLoading must not have consumed the registration", got, idx)
	}
}

// TestStartTaggedLoadRejectsSecondLoadForSameItem verifies startTaggedLoad
// refuses to double-tag a single queue item (e.g. a duplicate load trigger
// racing with an in-flight one for the same item) rather than silently
// clobbering the first registration.
func TestStartTaggedLoadRejectsSecondLoadForSameItem(t *testing.T) {
	item := &GuildQueueItem{
		Video:  youtube.VideoResponse{VideoID: "v1"},
		Stream: &youtube.YoutubeStream{StreamURL: "http://example.invalid/stream"},
	}
	p := &GuildPlayer{
		Loader: audio.NewLoader(),
		Queue:  &GuildQueue{Items: []*GuildQueueItem{item}},
	}

	p.startTaggedLoad(context.Background(), item)
	p.playbackLoadsMu.Lock()
	firstID := p.playbackItemLoads[item]
	p.playbackLoadsMu.Unlock()
	if firstID == 0 {
		t.Fatal("expected the first startTaggedLoad call to register a load request ID")
	}

	p.startTaggedLoad(context.Background(), item)
	p.playbackLoadsMu.Lock()
	secondID := p.playbackItemLoads[item]
	numLoads := len(p.playbackLoads)
	p.playbackLoadsMu.Unlock()
	if secondID != firstID {
		t.Fatalf("second startTaggedLoad for the same item overwrote the registration: %d -> %d", firstID, secondID)
	}
	if numLoads != 1 {
		t.Fatalf("expected exactly 1 registered load after a duplicate call, got %d", numLoads)
	}
}

// TestInvalidatePlaybackEpochLockedDropsInFlightLoadRegistrations verifies
// that invalidating the epoch (what every recovery/teardown path does)
// drops the load-tracking maps so any in-flight load result arriving after
// is unresolvable (acceptTaggedLoad returns nil) regardless of its own
// epoch tag.
func TestInvalidatePlaybackEpochLockedDropsInFlightLoadRegistrations(t *testing.T) {
	item := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "v1"}}
	p := &GuildPlayer{
		Queue:             &GuildQueue{Items: []*GuildQueueItem{item}},
		playbackLoads:     map[uint64]*GuildQueueItem{1: item},
		playbackItemLoads: map[*GuildQueueItem]uint64{item: 1},
	}
	epochBefore := p.playbackEpoch.Load()

	p.invalidatePlaybackEpochLocked()

	if got := p.playbackEpoch.Load(); got != epochBefore+1 {
		t.Errorf("playbackEpoch = %d, want %d", got, epochBefore+1)
	}
	if !p.playbackRecovering.Load() {
		t.Error("expected playbackRecovering=true immediately after invalidation")
	}
	// The old-epoch result for request 1 must not resolve even though it
	// would have matched before invalidation.
	got, idx := p.acceptTaggedLoad(audio.PlaybackNotification{
		Event:         audio.PlaybackLoaded,
		LoadRequestID: 1,
		PlaybackEpoch: epochBefore,
		LoadResult:    &audio.LoadResult{LoadRequestID: 1, PlaybackEpoch: epochBefore},
	})
	if got != nil || idx != -1 {
		t.Fatalf("in-flight registration survived invalidation: item=%v idx=%d", got, idx)
	}
}

// --- Delayed stale notification rejection (listenForPlaybackEvents) ---

// TestListenForPlaybackEventsRejectsStaleEpoch verifies a PlaybackCompleted
// notification tagged with a superseded epoch (the real shape of a delayed
// notification from a dead connection arriving after recovery already moved
// on) is ignored — it must not clear playbackState.Current for the NEW
// epoch's song.
func TestListenForPlaybackEventsRejectsStaleEpoch(t *testing.T) {
	p := &GuildPlayer{
		GuildID:              "test-guild",
		Player:               &audio.Player{Notifications: make(chan audio.PlaybackNotification, 1)},
		Queue:                &GuildQueue{},
		playbackState:        newPlaybackState(),
		playbackListenerStop: make(chan struct{}),
	}
	p.playbackEpoch.Store(2)
	p.playbackState.SetCurrent(SongInfo{Title: "current song for epoch 2", VideoID: "current-video"})

	p.listenForPlaybackEvents()
	defer close(p.playbackListenerStop)

	// Stale: tagged with epoch 1, one behind the current epoch 2.
	p.Player.Notifications <- audio.PlaybackNotification{Event: audio.PlaybackCompleted, PlaybackEpoch: 1}

	// Give the listener a chance to (wrongly) process it, then confirm it didn't.
	time.Sleep(100 * time.Millisecond)
	if current := p.playbackState.Current(); current == nil {
		t.Fatal("a stale-epoch PlaybackCompleted cleared Current — it should have been ignored")
	}

	// Sanity: the same event with the correct epoch must still be processed.
	p.Player.Notifications <- audio.PlaybackNotification{Event: audio.PlaybackCompleted, PlaybackEpoch: 2}
	deadline := time.NewTimer(500 * time.Millisecond)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for p.playbackState.Current() != nil {
		select {
		case <-deadline.C:
			t.Fatal("current-epoch PlaybackCompleted was not processed")
		case <-ticker.C:
		}
	}
}

// TestListenForPlaybackEventsRejectsWhileRecovering verifies notifications
// are ignored entirely while playbackRecovering is set, even if their epoch
// happens to still match — recovery is actively tearing down controller
// state and must be the only writer until it finishes.
func TestListenForPlaybackEventsRejectsWhileRecovering(t *testing.T) {
	p := &GuildPlayer{
		GuildID:              "test-guild",
		Player:               &audio.Player{Notifications: make(chan audio.PlaybackNotification, 1)},
		Queue:                &GuildQueue{},
		playbackState:        newPlaybackState(),
		playbackListenerStop: make(chan struct{}),
	}
	p.playbackState.SetCurrent(SongInfo{Title: "current song", VideoID: "current-video"})
	p.playbackRecovering.Store(true)

	p.listenForPlaybackEvents()
	defer close(p.playbackListenerStop)

	p.Player.Notifications <- audio.PlaybackNotification{Event: audio.PlaybackCompleted, PlaybackEpoch: p.playbackEpoch.Load()}
	time.Sleep(100 * time.Millisecond)
	if current := p.playbackState.Current(); current == nil {
		t.Fatal("PlaybackCompleted was processed while playbackRecovering was true")
	}

	p.playbackRecovering.Store(false)
	p.Player.Notifications <- audio.PlaybackNotification{Event: audio.PlaybackCompleted, PlaybackEpoch: p.playbackEpoch.Load()}
	deadline := time.NewTimer(500 * time.Millisecond)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for p.playbackState.Current() != nil {
		select {
		case <-deadline.C:
			t.Fatal("PlaybackCompleted was not processed once playbackRecovering cleared")
		case <-ticker.C:
		}
	}
}

// --- recoverVoiceForEpoch / finishFailedUserVoiceJoin / lockPlaybackEvents ---
//
// Reviewer-flagged follow-ups: a real PlaybackVoiceFailure is trustworthy
// evidence of a dead connection on its own — it must trigger recovery even
// though Player.IsPlaying()/IsPaused() say nothing is actively streaming
// (the failure happened on the send, not on some separately-tracked state),
// a stale-epoch failure must be ignored, concurrent failures for the same
// epoch must only ever admit one recovery attempt, and a failed
// user-directed voice join must only reopen the playbackRecovering gate it
// itself closed — never a later generation's.

// TestRecoverVoiceForEpochTriggersEvenWhenPlayerNotPlayingOrPaused verifies
// recoverVoiceForEpoch admits and completes a recovery purely from the
// epoch/lifecycle gates, independent of the audio Player's own
// playing/paused flags.
func TestRecoverVoiceForEpochTriggersEvenWhenPlayerNotPlayingOrPaused(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	recoveredVC := &discordgo.VoiceConnection{}

	audioPlayer, err := audio.NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	audioPlayer.SetPlaying(false)
	audioPlayer.SetPaused(true)

	p := &GuildPlayer{
		Queue:           &GuildQueue{notifications: make(chan QueueEvent, 1)},
		VoiceChannelID:  &channelID,
		VoiceConnection: oldVC,
		Player:          audioPlayer,
	}
	p.configureVoiceRecovery(3)
	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) { return recoveredVC, nil }
	p.voiceRecoveryDisconnect = func(*discordgo.VoiceConnection) error { return nil }

	p.recoverVoiceForEpoch(p.playbackEpoch.Load())

	p.VoiceChannelMutex.RLock()
	got := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if got != recoveredVC {
		t.Fatalf("recovery did not run despite a real failure event, because Player reported not-playing/paused: VoiceConnection=%v", got)
	}
}

// TestRecoverVoiceForEpochRejectsStaleEpoch verifies a failure tagged with
// an epoch that is no longer current is ignored outright.
func TestRecoverVoiceForEpochRejectsStaleEpoch(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	p := &GuildPlayer{
		Queue:           &GuildQueue{notifications: make(chan QueueEvent, 1)},
		VoiceChannelID:  &channelID,
		VoiceConnection: oldVC,
	}
	p.configureVoiceRecovery(3)
	staleEpoch := p.playbackEpoch.Load()
	p.playbackEpoch.Add(1) // epoch moved on for some other reason

	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) {
		t.Fatal("stale-epoch failure must not trigger a voice rejoin")
		return nil, nil
	}

	p.recoverVoiceForEpoch(staleEpoch)

	p.VoiceChannelMutex.RLock()
	got := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if got != oldVC {
		t.Fatalf("stale-epoch failure mutated VoiceConnection: got %v, want unchanged %v", got, oldVC)
	}
	if p.reconnectAttempts != 0 {
		t.Errorf("reconnectAttempts = %d, want 0 (no recovery should have been admitted)", p.reconnectAttempts)
	}
}

// TestRecoverVoiceForEpochAdmitsOnlyOnce verifies that two concurrent
// failure signals for the same epoch result in exactly one recovery
// attempt — the second call must see voiceRecoveryActive already held and
// back off rather than racing a second rejoin.
func TestRecoverVoiceForEpochAdmitsOnlyOnce(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	p := &GuildPlayer{
		Queue:           &GuildQueue{notifications: make(chan QueueEvent, 1)},
		VoiceChannelID:  &channelID,
		VoiceConnection: oldVC,
	}
	p.configureVoiceRecovery(3)

	var joinCalls atomic.Int32
	joinStarted := make(chan struct{}, 2)
	release := make(chan struct{})
	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) {
		joinCalls.Add(1)
		joinStarted <- struct{}{}
		<-release
		return &discordgo.VoiceConnection{}, nil
	}
	p.voiceRecoveryDisconnect = func(*discordgo.VoiceConnection) error { return nil }

	epoch := p.playbackEpoch.Load()
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.recoverVoiceForEpoch(epoch)
		}()
	}

	select {
	case <-joinStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("neither concurrent recoverVoiceForEpoch call started a rejoin")
	}
	// A brief window for a wrongly-admitted second attempt to also start.
	select {
	case <-joinStarted:
		t.Fatal("two concurrent failures for the same epoch both started a voice rejoin")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	wg.Wait()

	if got := joinCalls.Load(); got != 1 {
		t.Fatalf("voiceRecoveryJoin called %d time(s), want exactly 1", got)
	}
}

// TestFinishFailedUserVoiceJoinResetsOnlyMatchingGeneration verifies a
// failed user-directed join only reopens the playbackRecovering gate for
// the exact generation it closed — a newer generation's failed-join
// cleanup must leave an already-superseded generation's admission alone.
func TestFinishFailedUserVoiceJoinResetsOnlyMatchingGeneration(t *testing.T) {
	p := &GuildPlayer{}
	p.playbackRecovering.Store(true)
	p.voiceLifecycleGeneration = 5

	p.finishFailedUserVoiceJoin(4) // stale generation
	if !p.playbackRecovering.Load() {
		t.Fatal("finishFailedUserVoiceJoin reset admission for a stale (non-matching) generation")
	}

	p.finishFailedUserVoiceJoin(5) // exact matching generation
	if p.playbackRecovering.Load() {
		t.Fatal("finishFailedUserVoiceJoin did not reset admission for the exact matching generation")
	}
}

// TestFinishFailedUserVoiceJoinSkipsWhenRecoveryAlreadyReenabled verifies
// that even a matching generation does not reopen admission once some
// other path (a successful join, or recovery itself) has already
// reenabled voice recovery — that path owns the gate now.
func TestFinishFailedUserVoiceJoinSkipsWhenRecoveryAlreadyReenabled(t *testing.T) {
	p := &GuildPlayer{}
	p.playbackRecovering.Store(true)
	p.voiceLifecycleGeneration = 1
	p.voiceRecoveryEnabled = true // some other path already reenabled recovery

	p.finishFailedUserVoiceJoin(1)

	if !p.playbackRecovering.Load() {
		t.Fatal("finishFailedUserVoiceJoin reset admission even though voice recovery was already reenabled by a newer path")
	}
}

// TestLockPlaybackEventsReturnsFalseOnContextCancellation verifies the
// bounded lock wait gives up promptly on context cancellation rather than
// holding a goroutine indefinitely when playbackEventsMu is contended.
func TestLockPlaybackEventsReturnsFalseOnContextCancellation(t *testing.T) {
	p := &GuildPlayer{}
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() {
		done <- p.lockPlaybackEvents(ctx)
	}()

	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case ok := <-done:
		if ok {
			t.Fatal("lockPlaybackEvents returned true after its context was canceled")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lockPlaybackEvents did not return after context cancellation")
	}
}

// TestPlaybackVoiceFailureTriggersRecoveryAndRequeuesInterruptedItem is the
// end-to-end companion to audio's EOF-stage/dead-drain PlaybackVoiceFailure
// tests: once that notification reaches listenForPlaybackEvents, it must
// actually drive a real recovery attempt (not a mock) through to a
// completed rejoin, with the interrupted song requeued at the front and
// playbackState.Current cleared — the same guarantee the earlier
// mid-song-failure requeue test covers, exercised here via the real
// notification-driven dispatch path instead of calling recoverVoiceForEpoch
// directly.
func TestPlaybackVoiceFailureTriggersRecoveryAndRequeuesInterruptedItem(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	recoveredVC := &discordgo.VoiceConnection{}
	savedItem := &GuildQueueItem{Video: youtube.VideoResponse{Title: "interrupted", VideoID: "song"}}

	p := &GuildPlayer{
		GuildID:              "test-guild",
		Player:               &audio.Player{Notifications: make(chan audio.PlaybackNotification, 1)},
		Queue:                &GuildQueue{notifications: make(chan QueueEvent, 1)},
		VoiceChannelID:       &channelID,
		VoiceConnection:      oldVC,
		CurrentItem:          savedItem,
		playbackState:        newPlaybackState(),
		playbackListenerStop: make(chan struct{}),
	}
	p.playbackState.SetCurrent(SongInfo{Title: savedItem.Video.Title, VideoID: savedItem.Video.VideoID})
	p.configureVoiceRecovery(3)
	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) { return recoveredVC, nil }
	p.voiceRecoveryDisconnect = func(*discordgo.VoiceConnection) error { return nil }

	p.listenForPlaybackEvents()
	defer close(p.playbackListenerStop)

	videoID := savedItem.Video.VideoID
	p.Player.Notifications <- audio.PlaybackNotification{
		Event:         audio.PlaybackVoiceFailure,
		PlaybackEpoch: p.playbackEpoch.Load(),
		VideoID:       &videoID,
	}

	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		p.VoiceChannelMutex.RLock()
		got := p.VoiceConnection
		p.VoiceChannelMutex.RUnlock()
		if got == recoveredVC {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("PlaybackVoiceFailure did not drive a completed recovery in time")
		case <-ticker.C:
		}
	}

	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0].Video.VideoID != savedItem.Video.VideoID {
		t.Fatalf("expected the interrupted song requeued after recovery, got %v", got)
	}
	if current := p.playbackState.Current(); current != nil {
		t.Fatalf("playbackState.Current() = %+v, want nil after recovery commit", current)
	}
}

// --- Retry/exhaustion, cancellation preservation, card/speaking ordering ---

// TestRetryVoiceRecoveryExhaustsAfterMaxAttempts verifies that when every
// rejoin attempt fails, recovery retries exactly up to maxAttempts (not
// indefinitely) and then calls handleVoiceRecoveryFailure exactly once,
// clearing the connection and disabling further recovery.
func TestRetryVoiceRecoveryExhaustsAfterMaxAttempts(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	p := &GuildPlayer{
		Queue:           &GuildQueue{notifications: make(chan QueueEvent, 1)},
		VoiceChannelID:  &channelID,
		VoiceConnection: oldVC,
	}
	p.configureVoiceRecovery(2) // small so the attempt*2s retry timers stay fast
	p.voiceRecoveryDisconnect = func(*discordgo.VoiceConnection) error { return nil }

	var joinCalls atomic.Int32
	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) {
		joinCalls.Add(1)
		return nil, fmt.Errorf("join failed")
	}

	ctx, ok := p.beginVoiceRecovery()
	if !ok {
		t.Fatal("expected recovery admission")
	}
	p.runVoiceRecovery(ctx)

	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		p.voiceLifecycleMu.Lock()
		enabled := p.voiceRecoveryEnabled
		p.voiceLifecycleMu.Unlock()
		if !enabled {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("recovery never exhausted and called handleVoiceRecoveryFailure")
		case <-ticker.C:
		}
	}

	if got := joinCalls.Load(); got != 2 {
		t.Fatalf("voiceRecoveryJoin called %d time(s), want exactly 2 (maxAttempts)", got)
	}
	p.VoiceChannelMutex.RLock()
	gotVC := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if gotVC != nil {
		t.Fatalf("VoiceConnection = %v, want nil after exhausted recovery", gotVC)
	}

	// No further retry should fire after exhaustion settles.
	time.Sleep(200 * time.Millisecond)
	if got := joinCalls.Load(); got != 2 {
		t.Fatalf("voiceRecoveryJoin called %d time(s) after settling, want still exactly 2", got)
	}
}

// TestRetryVoiceRecoveryTimerCancellationPreservesNewOwner verifies that
// invalidating recovery (as a user-directed join or Reset would) while a
// retry's attempt*2s timer is pending prevents that stale retry from ever
// firing — it must not touch a newer connection/generation published after
// it was scheduled.
func TestRetryVoiceRecoveryTimerCancellationPreservesNewOwner(t *testing.T) {
	channelID := "voice-channel"
	oldVC := &discordgo.VoiceConnection{}
	newUserVC := &discordgo.VoiceConnection{}
	p := &GuildPlayer{
		Queue:           &GuildQueue{notifications: make(chan QueueEvent, 1)},
		VoiceChannelID:  &channelID,
		VoiceConnection: oldVC,
	}
	p.configureVoiceRecovery(5) // large enough that exhaustion doesn't race the test
	p.voiceRecoveryDisconnect = func(*discordgo.VoiceConnection) error { return nil }

	var joinCalls atomic.Int32
	p.voiceRecoveryJoin = func(string) (*discordgo.VoiceConnection, error) {
		joinCalls.Add(1)
		return nil, fmt.Errorf("join failed")
	}

	ctx, ok := p.beginVoiceRecovery()
	if !ok {
		t.Fatal("expected recovery admission")
	}
	p.runVoiceRecovery(ctx) // attempt 1 fails synchronously, schedules a ~2s retry timer

	if got := joinCalls.Load(); got != 1 {
		t.Fatalf("joinCalls = %d after the first attempt, want 1", got)
	}

	// A new user-directed join invalidates recovery while the retry timer
	// is still pending, then publishes its own connection.
	generation := p.beginUserVoiceJoin()
	if !p.publishUserVoiceJoin(generation, newUserVC, "voice-channel", time.Now()) {
		t.Fatal("expected the new user join to publish successfully")
	}

	// Wait out the retry timer's window (attempt=1 => 2s) plus slack.
	time.Sleep(3 * time.Second)

	if got := joinCalls.Load(); got != 1 {
		t.Fatalf("joinCalls = %d after the canceled retry's timer window, want still 1 (no stale retry fired)", got)
	}
	p.VoiceChannelMutex.RLock()
	gotVC := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if gotVC != newUserVC {
		t.Fatalf("VoiceConnection = %v, want the new user connection %v preserved untouched", gotVC, newUserVC)
	}
}

// TestNowPlayingCardHTTPDoesNotBlockTransitionLock verifies that
// sendNowPlayingCardWithEpoch releases playbackEventsMu before making its
// (potentially slow) HTTP call, so a concurrent recovery detach/commit can
// still acquire the transition lock while the card send is in flight.
func TestNowPlayingCardHTTPDoesNotBlockTransitionLock(t *testing.T) {
	audioPlayer, err := audio.NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	item := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "v1", Title: "song"}}
	p := &GuildPlayer{
		GuildID:     "g",
		Player:      audioPlayer,
		Queue:       &GuildQueue{},
		SongHistory: NewSongHistory(10),
		CurrentItem: item,
	}
	p.SetLastTextChannelID("text-channel")

	httpStarted := make(chan struct{})
	releaseHTTP := make(chan struct{})
	p.nowPlayingSend = func(string, string, *discordgo.MessageEmbed) (*discordgo.Message, error) {
		close(httpStarted)
		<-releaseHTTP
		return &discordgo.Message{ID: "msg-1"}, nil
	}
	defer p.stopNowPlayingUpdates()

	done := make(chan struct{})
	go func() {
		p.sendNowPlayingCardWithEpoch(item, p.playbackEpoch.Load())
		close(done)
	}()

	select {
	case <-httpStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("card send never reached the HTTP call")
	}

	lockCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if !p.lockPlaybackEvents(lockCtx) {
		t.Fatal("playbackEventsMu was held across the now-playing card's HTTP call")
	}
	p.playbackEventsMu.Unlock()

	close(releaseHTTP)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("sendNowPlayingCardWithEpoch did not return after HTTP completed")
	}
}

// TestNowPlayingCardStaleHTTPDoesNotOverwriteNewerCard verifies that a
// now-playing card's HTTP response completing after a newer card has
// already been published does not clobber the newer card's stored
// message/channel IDs or current item.
func TestNowPlayingCardStaleHTTPDoesNotOverwriteNewerCard(t *testing.T) {
	audioPlayer, err := audio.NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	itemA := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "a", Title: "song a"}}
	itemB := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "b", Title: "song b"}}
	p := &GuildPlayer{
		GuildID:     "g",
		Player:      audioPlayer,
		Queue:       &GuildQueue{},
		SongHistory: NewSongHistory(10),
		CurrentItem: itemA,
	}
	p.SetLastTextChannelID("text-channel")
	epoch := p.playbackEpoch.Load()

	releaseHTTP := make(chan struct{})
	p.nowPlayingSend = func(string, string, *discordgo.MessageEmbed) (*discordgo.Message, error) {
		<-releaseHTTP
		return &discordgo.Message{ID: "stale-msg"}, nil
	}
	defer p.stopNowPlayingUpdates()

	done := make(chan struct{})
	go func() {
		p.sendNowPlayingCardWithEpoch(itemA, epoch)
		close(done)
	}()

	time.Sleep(50 * time.Millisecond) // let it clear the lock and block in "HTTP"

	// A newer song starts and publishes its own card while the stale HTTP
	// for itemA is still in flight.
	p.currentItemMutex.Lock()
	p.CurrentItem = itemB
	p.currentItemMutex.Unlock()
	currentMsgID := "current-msg"
	p.nowPlayingMutex.Lock()
	p.NowPlayingMessageID = &currentMsgID
	p.nowPlayingCurrentItem = itemB
	p.nowPlayingMutex.Unlock()

	close(releaseHTTP)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("sendNowPlayingCardWithEpoch did not return after HTTP completed")
	}

	p.nowPlayingMutex.Lock()
	gotID := p.NowPlayingMessageID
	gotItem := p.nowPlayingCurrentItem
	p.nowPlayingMutex.Unlock()
	if gotItem != itemB || gotID == nil || *gotID != currentMsgID {
		t.Fatalf("stale card HTTP overwrote the newer card: item=%v id=%v", gotItem, gotID)
	}
}

// TestApplySpeakingIntentDropsStaleSequence verifies a late-delivered
// speaking intent whose sequence number is no longer the latest is
// dropped rather than re-applied over a newer intent that already won.
func TestApplySpeakingIntentDropsStaleSequence(t *testing.T) {
	channelID := "voice-channel"
	vc := &discordgo.VoiceConnection{}
	p := &GuildPlayer{VoiceChannelID: &channelID, VoiceConnection: vc}

	calls := make(chan bool, 4)
	p.voiceSpeaking = func(_ *discordgo.VoiceConnection, speaking bool) error {
		calls <- speaking
		return nil
	}

	epoch := p.playbackEpoch.Load()

	p.speakOnVCForEpoch(false, epoch)
	select {
	case got := <-calls:
		if got != false {
			t.Fatalf("first call = %v, want false", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first speaking call never reached voiceSpeaking")
	}
	staleSeq := p.speakingSequence.Load()

	p.speakOnVCForEpoch(true, epoch)
	select {
	case got := <-calls:
		if got != true {
			t.Fatalf("second call = %v, want true", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second speaking call never reached voiceSpeaking")
	}

	// A late-delivered OLD false intent (seq == staleSeq) arriving after
	// the newer true has already applied must be dropped, not reapplied.
	p.applySpeakingIntent(false, epoch, staleSeq)

	select {
	case got := <-calls:
		t.Fatalf("stale seq %d was applied (%v) after a newer seq already won", staleSeq, got)
	case <-time.After(200 * time.Millisecond):
		// good — nothing else reached voiceSpeaking
	}
}

// TestListenForPlaybackEventsFencesStaleInvocationID verifies that a
// PlaybackSilenced (or any playback event) carrying a PlaybackInvocationID
// older than the one the listener has already observed is ignored outright
// — a stop's fade-completion event arriving late, after a newer playback
// invocation already started, must never toggle that newer invocation's
// speaking state. A current/newer invocation ID must still apply and
// advance the listener's tracked invocation forward.
func TestListenForPlaybackEventsFencesStaleInvocationID(t *testing.T) {
	channelID := "voice-channel"
	vc := &discordgo.VoiceConnection{}
	p := &GuildPlayer{
		GuildID:              "test-guild",
		Player:               &audio.Player{Notifications: make(chan audio.PlaybackNotification, 1)},
		Queue:                &GuildQueue{},
		playbackState:        newPlaybackState(),
		playbackListenerStop: make(chan struct{}),
		VoiceChannelID:       &channelID,
		VoiceConnection:      vc,
	}
	p.activePlaybackInvocationID = 5

	calls := make(chan bool, 4)
	p.voiceSpeaking = func(_ *discordgo.VoiceConnection, speaking bool) error {
		calls <- speaking
		return nil
	}

	p.listenForPlaybackEvents()
	defer close(p.playbackListenerStop)

	// Stale: invocation ID 3 is older than the already-observed 5 — must
	// never drive a speaking intent.
	p.Player.Notifications <- audio.PlaybackNotification{
		Event:                audio.PlaybackSilenced,
		PlaybackEpoch:        p.playbackEpoch.Load(),
		PlaybackInvocationID: 3,
	}
	select {
	case got := <-calls:
		t.Fatalf("a stale invocation ID (3 < 5) drove a speaking intent: %v", got)
	case <-time.After(200 * time.Millisecond):
		// good — nothing reached voiceSpeaking
	}

	// Current/newer: invocation ID 6 is newer than 5 — must apply and
	// advance the listener's tracked invocation forward.
	p.Player.Notifications <- audio.PlaybackNotification{
		Event:                audio.PlaybackSilenced,
		PlaybackEpoch:        p.playbackEpoch.Load(),
		PlaybackInvocationID: 6,
	}
	select {
	case got := <-calls:
		if got != false {
			t.Fatalf("speaking intent = %v, want false (PlaybackSilenced)", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a current invocation ID (6) never drove a speaking intent")
	}

	p.playbackEventsMu.Lock()
	gotInvocationID := p.activePlaybackInvocationID
	p.playbackEventsMu.Unlock()
	if gotInvocationID != 6 {
		t.Fatalf("activePlaybackInvocationID = %d, want 6 after a newer event", gotInvocationID)
	}
}

// --- User-facing error redaction regression tests ---
//
// Underlying extractor/playback errors can contain signed stream URLs,
// query-string tokens, or other secrets. discord.SendFollowup/UpdateMessage
// make real outbound HTTP calls with no test seam, so these tests install a
// fake http.DefaultClient.Transport (process-global, restored via
// t.Cleanup) that captures the outgoing JSON body instead of making any
// real network request — letting these tests assert on the exact
// user-facing "content" without ever touching Discord's API.

// capturingTransport records every request body it sees and returns a
// canned empty response, intercepting outbound HTTP without any real
// network access.

func TestHandleAddStreamExtractionFailureSendsRedactedResponse(t *testing.T) {
	requests := make(chan *discord.FollowUpRequest, 1)
	binDir := t.TempDir()
	ytDlp := filepath.Join(binDir, "yt-dlp")
	script := "#!/bin/sh\necho 'ERROR: [youtube] test-video: connection failed https://signed.example.com/stream?api_key=SECRETKEY123' >&2\nexit 1\n"
	if err := os.WriteFile(ytDlp, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := os.Getenv("PATH")
	if err := os.Setenv("PATH", binDir+string(os.PathListSeparator)+oldPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Setenv("PATH", oldPath) })

	item := &GuildQueueItem{
		Video:       youtube.VideoResponse{Title: "Secret song", VideoID: "test-video"},
		Interaction: &GuildQueueItemInteraction{UserID: "user", InteractionToken: "token", AppID: "app"},
		streamReady: make(chan struct{}),
	}
	player := &GuildPlayer{
		GuildID:       "guild",
		Queue:         &GuildQueue{Items: []*GuildQueueItem{item}, notifications: make(chan QueueEvent, 1)},
		playbackState: newPlaybackState(),
		updateMessage: func(request *discord.FollowUpRequest) { requests <- request },
	}
	player.playbackRecovering.Store(true) // Keep the test focused on error reporting, not post-load playback.
	player.handleAdd(QueueEvent{Type: EventAdd, Item: item})

	select {
	case request := <-requests:
		if strings.Contains(request.Content, "signed.example.com") || strings.Contains(request.Content, "SECRETKEY123") {
			t.Fatalf("handleAdd followup leaked the raw extraction error: %q", request.Content)
		}
		if !strings.Contains(request.Content, "Can't play **Secret song** right now") {
			t.Fatalf("handleAdd followup content = %q, want generic playback failure", request.Content)
		}
		if request.Flags != 64 {
			t.Fatalf("followup flags = %d, want ephemeral flag 64", request.Flags)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for handleAdd followup")
	}
}

type capturingTransport struct {
	mu       sync.Mutex
	bodies   []string
	requests []*http.Request
}

func (c *capturingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		req.Body.Close()
	}
	c.mu.Lock()
	c.bodies = append(c.bodies, string(body))
	c.requests = append(c.requests, req)
	c.mu.Unlock()
	return &http.Response{
		StatusCode: 204,
		Status:     "204 No Content",
		Body:       io.NopCloser(bytes.NewReader(nil)),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func (c *capturingTransport) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.bodies...)
}

// installCapturingHTTPTransport replaces http.DefaultClient.Transport (what
// discord.SendFollowup/UpdateMessage use) for the duration of the test.
func installCapturingHTTPTransport(t *testing.T) *capturingTransport {
	t.Helper()
	ct := &capturingTransport{}
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = ct
	t.Cleanup(func() {
		http.DefaultClient.Transport = old
	})
	return ct
}

// waitForCapturedRequest polls for at least n captured HTTP bodies.
func waitForCapturedRequest(t *testing.T, ct *capturingTransport, n int, timeout time.Duration) []string {
	t.Helper()
	deadline := time.After(timeout)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if got := ct.snapshot(); len(got) >= n {
			return got
		}
		select {
		case <-deadline:
			t.Fatalf("expected at least %d captured HTTP request(s), got %d", n, len(ct.snapshot()))
		case <-ticker.C:
		}
	}
}

const fakeSignedURLSecret = "https://signed.example.com/stream?api_key=SECRETKEY123&expires=999"

// TestListenForLoadEventsMaxAttemptsRemovalRedactsErrorKeepsTimeoutClassification
// verifies that when a load error exhausts max attempts, the permanent-removal
// followup still correctly classifies an "ffmpeg timed out" error (distinct
// wording) while never including the raw error text — which here contains a
// fake signed URL with an API key — in the user-facing message.
func TestListenForLoadEventsMaxAttemptsRemovalRedactsErrorKeepsTimeoutClassification(t *testing.T) {
	ct := installCapturingHTTPTransport(t)

	item := &GuildQueueItem{
		Video:       youtube.VideoResponse{Title: "Secret Song", VideoID: "secret-video"},
		MaxAttempts: 1,
		Interaction: &GuildQueueItemInteraction{UserID: "u1", InteractionToken: "tok", AppID: "app"},
	}
	p := &GuildPlayer{
		GuildID:          "g",
		Queue:            &GuildQueue{Items: []*GuildQueueItem{item}, notifications: make(chan QueueEvent, 1)},
		Loader:           &audio.Loader{Notifications: make(chan audio.PlaybackNotification, 1)},
		loadListenerStop: make(chan struct{}),
		playbackState:    newPlaybackState(),
	}
	p.playbackLoads = map[uint64]*GuildQueueItem{1: item}
	p.playbackItemLoads = map[*GuildQueueItem]uint64{item: 1}

	p.listenForLoadEvents()
	defer close(p.loadListenerStop)

	fakeErr := fmt.Errorf("ffmpeg timed out while fetching %s (403)", fakeSignedURLSecret)
	videoID := item.Video.VideoID
	p.Loader.Notifications <- audio.PlaybackNotification{
		Event:         audio.PlaybackLoadError,
		PlaybackEpoch: p.playbackEpoch.Load(),
		LoadRequestID: 1,
		VideoID:       &videoID,
		Error:         &fakeErr,
	}

	bodies := waitForCapturedRequest(t, ct, 1, 2*time.Second)
	content := bodies[0]

	if !strings.Contains(content, "too long") {
		t.Fatalf("captured content = %q, want the ffmpeg-timeout classification wording ('too long')", content)
	}
	if !strings.Contains(content, "Permanently removed") {
		t.Fatalf("captured content = %q, want the permanent-removal wording", content)
	}
	if strings.Contains(content, "signed.example.com") || strings.Contains(content, "api_key") || strings.Contains(content, "SECRETKEY123") {
		t.Fatalf("captured content leaked the raw error/secret URL: %q", content)
	}

	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("expected the item removed from the queue after exhausting max attempts, got %v", got)
	}
}

// TestListenForLoadEventsRetryRedactsNonTimeoutError verifies the ordinary
// retry path (not yet at max attempts, not a 403) sends a generic retry
// message that never includes the raw error/secret.
func TestListenForLoadEventsRetryRedactsNonTimeoutError(t *testing.T) {
	ct := installCapturingHTTPTransport(t)

	item := &GuildQueueItem{
		Video:       youtube.VideoResponse{Title: "Secret Song 2", VideoID: "secret-video-2"},
		MaxAttempts: 3,
		Interaction: &GuildQueueItemInteraction{UserID: "u1", InteractionToken: "tok", AppID: "app"},
	}
	p := &GuildPlayer{
		GuildID:          "g",
		Queue:            &GuildQueue{Items: []*GuildQueueItem{item}, notifications: make(chan QueueEvent, 1)},
		Loader:           &audio.Loader{Notifications: make(chan audio.PlaybackNotification, 1)},
		loadListenerStop: make(chan struct{}),
		playbackState:    newPlaybackState(),
	}
	p.playbackLoads = map[uint64]*GuildQueueItem{1: item}
	p.playbackItemLoads = map[*GuildQueueItem]uint64{item: 1}

	p.listenForLoadEvents()
	defer close(p.loadListenerStop)

	fakeErr := fmt.Errorf("decode failed for %s", fakeSignedURLSecret)
	videoID := item.Video.VideoID
	p.Loader.Notifications <- audio.PlaybackNotification{
		Event:         audio.PlaybackLoadError,
		PlaybackEpoch: p.playbackEpoch.Load(),
		LoadRequestID: 1,
		VideoID:       &videoID,
		Error:         &fakeErr,
	}

	bodies := waitForCapturedRequest(t, ct, 1, 2*time.Second)
	content := bodies[0]

	if !strings.Contains(content, "retrying") {
		t.Fatalf("captured content = %q, want the retry wording", content)
	}
	if strings.Contains(content, "signed.example.com") || strings.Contains(content, "api_key") || strings.Contains(content, "SECRETKEY123") {
		t.Fatalf("captured content leaked the raw error/secret URL: %q", content)
	}

	if got := p.GetQueueSnapshot(); len(got) != 1 {
		t.Fatalf("expected the item still queued for retry, got %v", got)
	}
}

// loadRetryTaskTracker joins the listener's retry task tree without a
// WaitGroup Add/Wait race. A parent remains counted until it synchronously
// registers any child through dispatch. Once the listener is joined and the
// count reaches zero, wait closes registration under the same mutex.
type loadRetryTaskTracker struct {
	mu      sync.Mutex
	active  int
	nextID  int
	late    int
	accept  bool
	changed chan struct{}
	before  func(int)
}

func newLoadRetryTaskTracker(before func(int)) *loadRetryTaskTracker {
	return &loadRetryTaskTracker{
		accept:  true,
		changed: make(chan struct{}),
		before:  before,
	}
}

func (tr *loadRetryTaskTracker) signalLocked() {
	close(tr.changed)
	tr.changed = make(chan struct{})
}

func (tr *loadRetryTaskTracker) dispatch(fn func()) {
	tr.mu.Lock()
	if !tr.accept {
		tr.late++
		tr.mu.Unlock()
		// Do not silently lose late work. Run it inline (all production call
		// sites are outside playbackEventsMu) and make wait report the protocol
		// violation.
		fn()
		return
	}
	tr.nextID++
	id := tr.nextID
	tr.active++
	tr.signalLocked()
	tr.mu.Unlock()

	go func() {
		defer func() {
			tr.mu.Lock()
			tr.active--
			tr.signalLocked()
			tr.mu.Unlock()
		}()
		if tr.before != nil {
			tr.before(id)
		}
		fn()
	}()
}

func (tr *loadRetryTaskTracker) wait(ctx context.Context, listenerDone <-chan struct{}) error {
	select {
	case <-listenerDone:
	case <-ctx.Done():
		return ctx.Err()
	}

	for {
		tr.mu.Lock()
		if tr.active == 0 {
			tr.accept = false
			late := tr.late
			tr.mu.Unlock()
			if late != 0 {
				return fmt.Errorf("%d load retry task(s) registered after task-tree drain", late)
			}
			return nil
		}
		changed := tr.changed
		tr.mu.Unlock()

		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func waitForSignal(t *testing.T, ch <-chan struct{}, failure string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal(failure)
	}
}

// TestLoadRetryTaskTrackerReportsLateRegistration exercises the closed-gate
// path: a late task is reported and executed rather than silently discarded.
func TestLoadRetryTaskTrackerReportsLateRegistration(t *testing.T) {
	listenerDone := make(chan struct{})
	close(listenerDone)
	tracker := newLoadRetryTaskTracker(nil)
	if err := tracker.wait(context.Background(), listenerDone); err != nil {
		t.Fatalf("initial empty task tree did not drain: %v", err)
	}
	ran := false
	tracker.dispatch(func() { ran = true })
	if !ran {
		t.Fatal("late task was silently dropped")
	}
	if err := tracker.wait(context.Background(), listenerDone); err == nil {
		t.Fatal("late task registration was not reported")
	}
}

// TestListenForLoadEventsOn403NeverSendsAMessage verifies that a 403 takes
// the refresh path, retains the queued item, and emits no followup after the
// listener and all refresh/play-next descendants have reached quiescence.
func TestListenForLoadEventsOn403NeverSendsAMessage(t *testing.T) {
	refreshStarted := make(chan struct{})
	childStarted := make(chan struct{})
	releaseChild := make(chan struct{})
	tracker := newLoadRetryTaskTracker(func(id int) {
		if id == 2 {
			close(childStarted)
			<-releaseChild
		}
	})

	itemCtx, cancelItem := context.WithCancel(context.Background())
	item := &GuildQueueItem{
		Video:       youtube.VideoResponse{Title: "Secret Song 3", VideoID: "secret-video-3"},
		MaxAttempts: 3,
		Context:     itemCtx,
		Interaction: &GuildQueueItemInteraction{UserID: "u1", InteractionToken: "tok", AppID: "app"},
	}
	p := &GuildPlayer{
		GuildID:          "g",
		Queue:            &GuildQueue{Items: []*GuildQueueItem{item}, notifications: make(chan QueueEvent, 1)},
		Loader:           audio.NewLoader(),
		loadListenerStop: make(chan struct{}),
		loadListenerDone: make(chan struct{}),
		playbackState:    newPlaybackState(),
		streamResolver: func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
			close(refreshStarted)
			return nil, errors.New("deterministic refresh failure in test")
		},
		loadRetryDispatch: tracker.dispatch,
	}
	var followupMu sync.Mutex
	var followups []*discord.FollowUpRequest
	p.loadFollowupDispatch = func(req *discord.FollowUpRequest) {
		followupMu.Lock()
		defer followupMu.Unlock()
		followups = append(followups, req)
	}
	p.playbackLoads = map[uint64]*GuildQueueItem{1: item}
	p.playbackItemLoads = map[*GuildQueueItem]uint64{item: 1}

	var stopOnce, releaseOnce sync.Once
	stopListener := func() { stopOnce.Do(func() { close(p.loadListenerStop) }) }
	release := func() { releaseOnce.Do(func() { close(releaseChild) }) }
	join := func() error {
		cancelItem()
		release()
		stopListener()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		return tracker.wait(ctx, p.loadListenerDone)
	}
	t.Cleanup(func() {
		if err := join(); err != nil {
			t.Errorf("failed to join 403 listener/task tree during cleanup: %v", err)
		}
	})

	p.listenForLoadEvents()
	fakeErr := fmt.Errorf("403 Forbidden fetching %s", fakeSignedURLSecret)
	videoID := item.Video.VideoID
	p.Loader.Notifications <- audio.PlaybackNotification{
		Event:         audio.PlaybackLoadError,
		PlaybackEpoch: p.playbackEpoch.Load(),
		LoadRequestID: 1,
		VideoID:       &videoID,
		Error:         &fakeErr,
	}

	waitForSignal(t, refreshStarted, "403 load error did not enter the test-controlled refresh path")
	waitForSignal(t, childStarted, "failed refresh did not synchronously register its play-next child")

	// Keep the downstream playNext fixture terminal: an epoch-recovery gate
	// makes it return before it can start an unrelated load or playback goroutine.
	p.playbackRecovering.Store(true)
	release()
	if err := join(); err != nil {
		t.Fatalf("listener and 403 retry task tree did not quiesce: %v", err)
	}

	followupMu.Lock()
	gotFollowups := len(followups)
	followupMu.Unlock()
	if gotFollowups != 0 {
		t.Fatalf("403 load error dispatched %d followup(s), want 0", gotFollowups)
	}
	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0] != item {
		t.Fatalf("expected the same item to remain queued after 403 refresh failure, got %#v", got)
	}
	if item.LoadAttempts != 1 {
		t.Fatalf("403 retry load attempts = %d, want 1", item.LoadAttempts)
	}
}

// TestListenForLoadEvents403TimeoutCancelsAndJoins verifies a refresh blocked
// in its resolver is canceled and fully joined after the caller's wait times out.
func TestListenForLoadEvents403TimeoutCancelsAndJoins(t *testing.T) {
	refreshStarted := make(chan struct{})
	releaseResolver := make(chan struct{})
	tracker := newLoadRetryTaskTracker(nil)
	itemCtx, cancelItem := context.WithCancel(context.Background())
	item := &GuildQueueItem{
		Video:       youtube.VideoResponse{Title: "Secret Song timeout", VideoID: "secret-video-timeout"},
		MaxAttempts: 3,
		Context:     itemCtx,
		Interaction: &GuildQueueItemInteraction{UserID: "u1", InteractionToken: "tok", AppID: "app"},
	}
	p := &GuildPlayer{
		GuildID:          "g",
		Queue:            &GuildQueue{Items: []*GuildQueueItem{item}, notifications: make(chan QueueEvent, 1)},
		Loader:           audio.NewLoader(),
		loadListenerStop: make(chan struct{}),
		loadListenerDone: make(chan struct{}),
		playbackState:    newPlaybackState(),
		streamResolver: func(ctx context.Context, _ youtube.VideoResponse) (*youtube.YoutubeStream, error) {
			close(refreshStarted)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-releaseResolver:
				return nil, errors.New("released after timeout cleanup")
			}
		},
		loadRetryDispatch: tracker.dispatch,
	}
	var followupMu sync.Mutex
	var followups []*discord.FollowUpRequest
	p.loadFollowupDispatch = func(req *discord.FollowUpRequest) {
		followupMu.Lock()
		defer followupMu.Unlock()
		followups = append(followups, req)
	}
	p.playbackLoads = map[uint64]*GuildQueueItem{1: item}
	p.playbackItemLoads = map[*GuildQueueItem]uint64{item: 1}

	var stopOnce, releaseOnce sync.Once
	stopListener := func() { stopOnce.Do(func() { close(p.loadListenerStop) }) }
	release := func() { releaseOnce.Do(func() { close(releaseResolver) }) }
	join := func(ctx context.Context) error { return tracker.wait(ctx, p.loadListenerDone) }
	t.Cleanup(func() {
		cancelItem()
		release()
		stopListener()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := join(ctx); err != nil {
			t.Errorf("failed to join timed-out 403 listener/task tree during cleanup: %v", err)
		}
	})

	p.listenForLoadEvents()
	fakeErr := fmt.Errorf("403 Forbidden fetching %s", fakeSignedURLSecret)
	videoID := item.Video.VideoID
	p.Loader.Notifications <- audio.PlaybackNotification{
		Event:         audio.PlaybackLoadError,
		PlaybackEpoch: p.playbackEpoch.Load(),
		LoadRequestID: 1,
		VideoID:       &videoID,
		Error:         &fakeErr,
	}
	waitForSignal(t, refreshStarted, "403 load error did not enter the blocked resolver")
	stopListener()

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelWait()
	if err := join(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked refresh join error = %v, want deadline exceeded", err)
	}

	// Timeout cleanup must cancel the resolver, release its test barrier, and
	// then join both the listener and any retry descendants before returning.
	cancelItem()
	release()
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), time.Second)
	defer cancelCleanup()
	if err := join(cleanupCtx); err != nil {
		t.Fatalf("timed-out resolver did not cancel and join: %v", err)
	}

	followupMu.Lock()
	gotFollowups := len(followups)
	followupMu.Unlock()
	if gotFollowups != 0 {
		t.Fatalf("timed-out 403 load error dispatched %d followup(s), want 0", gotFollowups)
	}
	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0] != item {
		t.Fatalf("expected the same item to remain queued after canceled refresh, got %#v", got)
	}
}

// TestListenForPlaybackEventsGenericErrorRedactsMessage verifies the
// PlaybackError path's user-facing followup is the fixed generic message,
// never the raw underlying error (which here contains a fake secret URL).
func TestListenForPlaybackEventsGenericErrorRedactsMessage(t *testing.T) {
	ct := installCapturingHTTPTransport(t)

	item := &GuildQueueItem{
		Video:       youtube.VideoResponse{Title: "Secret Song 4", VideoID: "secret-video-4"},
		Interaction: &GuildQueueItemInteraction{UserID: "u1", InteractionToken: "tok", AppID: "app"},
	}
	p := &GuildPlayer{
		GuildID:              "g",
		Player:               &audio.Player{Notifications: make(chan audio.PlaybackNotification, 1)},
		Queue:                &GuildQueue{Items: []*GuildQueueItem{item}},
		playbackState:        newPlaybackState(),
		playbackListenerStop: make(chan struct{}),
	}

	p.listenForPlaybackEvents()
	defer close(p.playbackListenerStop)

	fakeErr := fmt.Errorf("connection reset fetching %s", fakeSignedURLSecret)
	videoID := item.Video.VideoID
	p.Player.Notifications <- audio.PlaybackNotification{
		Event:         audio.PlaybackError,
		PlaybackEpoch: p.playbackEpoch.Load(),
		VideoID:       &videoID,
		Error:         &fakeErr,
	}

	bodies := waitForCapturedRequest(t, ct, 1, 2*time.Second)
	content := bodies[0]

	if !strings.Contains(content, "Something went wrong while playing") {
		t.Fatalf("captured content = %q, want the fixed generic playback-error wording", content)
	}
	if strings.Contains(content, "signed.example.com") || strings.Contains(content, "api_key") || strings.Contains(content, "SECRETKEY123") {
		t.Fatalf("captured content leaked the raw error/secret URL: %q", content)
	}
}

func TestDetachVoiceRecoveryCapturesTaggedPositionAndCarriesRewindOffset(t *testing.T) {
	player, err := audio.NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	const epoch uint64 = 91
	const start = 30 * time.Second
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 50)}
	drainDone := make(chan struct{})
	go func() {
		for {
			select {
			case <-vc.OpusSend:
			case <-drainDone:
				return
			}
		}
	}()
	ffmpegDir := t.TempDir()
	ffmpegPath := filepath.Join(ffmpegDir, "ffmpeg")
	if err := os.WriteFile(ffmpegPath, []byte("#!/bin/sh\nhead -c 3840 /dev/zero\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := os.Getenv("PATH")
	if err := os.Setenv("PATH", ffmpegDir+string(os.PathListSeparator)+oldPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Setenv("PATH", oldPath) })
	loader := audio.NewLoader()
	loader.Load(context.Background(), audio.LoadJob{URL: "fake://source", VideoID: "recover-song", Title: "recover-song", StartOffset: start})
	var data *audio.LoadResult
	loadDeadline := time.After(5 * time.Second)
	for data == nil {
		select {
		case event := <-loader.Notifications:
			if event.Event == audio.PlaybackLoadError {
				t.Fatalf("fake ffmpeg load failed: %v", event.Error)
			}
			if event.Event == audio.PlaybackLoaded {
				data = event.LoadResult
			}
		case <-loadDeadline:
			t.Fatal("timed out waiting for fake ffmpeg load")
		}
	}
	data.Duration = 120 * time.Second
	done := make(chan error, 1)
	go func() { done <- player.PlayWithEpoch(context.Background(), data, vc, epoch) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("PlayWithEpoch: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("player did not finish")
	}
	close(drainDone)

	var invocationID uint64
	for {
		select {
		case event := <-player.Notifications:
			if event.Event == audio.PlaybackStarted {
				invocationID = event.PlaybackInvocationID
			}
		default:
			goto notificationsDrained
		}
	}
notificationsDrained:
	if invocationID == 0 {
		t.Fatal("player emitted no nonzero song invocation ID")
	}
	position, ok := player.RecoveryPosition(epoch, invocationID, "recover-song")
	if !ok {
		t.Fatal("player did not retain matching song position after exit")
	}

	channelID := "voice-channel"
	oldItem := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "recover-song", Title: "recover-song"}, ProbedDuration: 120 * time.Second}
	queue := &GuildQueue{Items: []*GuildQueueItem{}, notifications: make(chan QueueEvent, 2)}
	guildPlayer := &GuildPlayer{Queue: queue, VoiceChannelID: &channelID, VoiceConnection: vc, CurrentItem: oldItem, Player: player}
	guildPlayer.playbackEpoch.Store(epoch)
	guildPlayer.activePlaybackInvocationID = invocationID
	guildPlayer.configureVoiceRecovery(2)
	recoveryCtx, admitted := guildPlayer.beginVoiceRecovery()
	if !admitted {
		t.Fatal("failed to admit recovery")
	}
	saved, gotChannel, _, detached := guildPlayer.detachVoiceForRecovery(recoveryCtx)
	if !detached || saved != oldItem {
		t.Fatalf("detach result saved=%p detached=%t, want original item", saved, detached)
	}
	if gotChannel != channelID {
		t.Fatalf("detached channel = %q, want %q", gotChannel, channelID)
	}
	wantOffset := position - time.Duration(cap(vc.OpusSend))*20*time.Millisecond - time.Second
	if saved.RecoveryOffset != wantOffset {
		t.Fatalf("recovery offset = %s, want position - full send buffer - 1s = %s", saved.RecoveryOffset, wantOffset)
	}
	if saved.RecoveryOffset >= position {
		t.Fatalf("recovery offset %s is not rewound from estimate %s", saved.RecoveryOffset, position)
	}

	recoveredVC := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 50)}
	if !guildPlayer.commitVoiceRecovery(recoveryCtx, recoveredVC, saved) {
		t.Fatal("commitVoiceRecovery failed")
	}
	queue.Mutex.Lock()
	if len(queue.Items) == 0 {
		queue.Mutex.Unlock()
		t.Fatal("recovered song was not queued")
	}
	fresh := queue.Items[0]
	queue.Mutex.Unlock()
	if fresh == oldItem {
		t.Fatal("recovery reused old queue item")
	}
	if fresh.RecoveryOffset != wantOffset {
		t.Fatalf("fresh item offset = %s, want %s", fresh.RecoveryOffset, wantOffset)
	}
	if fresh.Video.VideoID != oldItem.Video.VideoID {
		t.Fatalf("fresh item video ID = %q, want %q", fresh.Video.VideoID, oldItem.Video.VideoID)
	}
}

func TestRecoverySeekFailureRetriesAtZeroOffsetEvenNearRetryLimit(t *testing.T) {
	ffmpegDir := t.TempDir()
	argsPath := filepath.Join(ffmpegDir, "args.txt")
	ffmpegPath := filepath.Join(ffmpegDir, "ffmpeg")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"FFMPEG_ARGS_PATH\"\nhead -c 3840 /dev/zero\n"
	script = strings.ReplaceAll(script, "FFMPEG_ARGS_PATH", argsPath)
	if err := os.WriteFile(ffmpegPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := os.Getenv("PATH")
	if err := os.Setenv("PATH", ffmpegDir+string(os.PathListSeparator)+oldPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Setenv("PATH", oldPath) })

	item := &GuildQueueItem{
		Video:          youtube.VideoResponse{VideoID: "seek-retry", Title: "seek-retry"},
		Stream:         &youtube.YoutubeStream{StreamURL: "fake://stream", VideoID: "seek-retry"},
		RecoveryOffset: 30 * time.Second,
		LoadAttempts:   2,
		MaxAttempts:    3,
		streamReady:    make(chan struct{}),
	}
	close(item.streamReady)
	loader := audio.NewLoader()
	p := &GuildPlayer{
		Queue:             &GuildQueue{Items: []*GuildQueueItem{item}, notifications: make(chan QueueEvent, 2)},
		Loader:            loader,
		playbackState:     newPlaybackState(),
		loadListenerStop:  make(chan struct{}),
		playbackLoads:     map[uint64]*GuildQueueItem{1: item},
		playbackItemLoads: map[*GuildQueueItem]uint64{item: 1},
	}
	p.playbackState.SetCurrent(SongInfo{VideoID: "already-playing"})
	const epoch uint64 = 5
	p.playbackEpoch.Store(epoch)
	p.listenForLoadEvents()
	defer close(p.loadListenerStop)
	failure := errors.New("recovery seek could not be verified")
	videoID := item.Video.VideoID
	loader.Notifications <- audio.PlaybackNotification{PlaybackEpoch: epoch, LoadRequestID: 1, Event: audio.PlaybackLoadError, VideoID: &videoID, Error: &failure}

	deadline := time.After(10 * time.Second)
	for {
		p.playbackEventsMu.Lock()
		loaded := item.LoadResult != nil
		offset, attempts := item.RecoveryOffset, item.LoadAttempts
		p.playbackEventsMu.Unlock()
		if loaded {
			if offset != 0 {
				t.Fatalf("retry retained offset %s after non-403 seek failure", offset)
			}
			if attempts != 1 {
				t.Fatalf("attempt counter = %d, want reserved zero-offset attempt 1 after exhausted retry budget", attempts)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for zero-offset retry to load")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), "-ss") {
		t.Fatalf("zero-offset fallback unexpectedly supplied -ss: %q", args)
	}
}

func TestRecovery403RefreshPreservesOffsetForRetriedLoad(t *testing.T) {
	dir := t.TempDir()
	argsPath := filepath.Join(dir, "ffmpeg-args.txt")
	ytDlp := filepath.Join(dir, "yt-dlp")
	ffmpeg := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(ytDlp, []byte("#!/bin/sh\necho 'https://refreshed.example/audio'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"ARGS_PATH\"\nhead -c 3840 /dev/zero\n"
	script = strings.ReplaceAll(script, "ARGS_PATH", argsPath)
	if err := os.WriteFile(ffmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := os.Getenv("PATH")
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+oldPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Setenv("PATH", oldPath) })

	item := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "same-song", Title: "same-song"}, Stream: &youtube.YoutubeStream{StreamURL: "https://expired.example/audio"}, RecoveryOffset: 30 * time.Second, MaxAttempts: 3, streamReady: make(chan struct{})}
	close(item.streamReady)
	loader := audio.NewLoader()
	p := &GuildPlayer{Queue: &GuildQueue{Items: []*GuildQueueItem{item}, notifications: make(chan QueueEvent, 2)}, Loader: loader, playbackState: newPlaybackState(), loadListenerStop: make(chan struct{}), playbackLoads: map[uint64]*GuildQueueItem{1: item}, playbackItemLoads: map[*GuildQueueItem]uint64{item: 1}}
	p.playbackState.SetCurrent(SongInfo{VideoID: "currently-playing"})
	const epoch uint64 = 6
	p.playbackEpoch.Store(epoch)
	p.listenForLoadEvents()
	defer close(p.loadListenerStop)
	failure := errors.New("403 Forbidden")
	videoID := item.Video.VideoID
	loader.Notifications <- audio.PlaybackNotification{PlaybackEpoch: epoch, LoadRequestID: 1, Event: audio.PlaybackLoadError, VideoID: &videoID, Error: &failure}

	deadline := time.After(10 * time.Second)
	for {
		p.playbackEventsMu.Lock()
		loaded := item.LoadResult != nil
		offset := item.RecoveryOffset
		p.playbackEventsMu.Unlock()
		if loaded {
			if offset != 30*time.Second {
				t.Fatalf("403 retry changed recovery offset to %s", offset)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for refreshed 403 retry")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "-ss\n30.000\n") {
		t.Fatalf("403 retry did not preserve seek offset, ffmpeg args: %q", args)
	}
	if item.Stream == nil || item.Stream.StreamURL != "https://refreshed.example/audio" {
		t.Fatalf("stream URL was not refreshed: %+v", item.Stream)
	}
}
