package controller

import (
	"context"
	"testing"
	"time"

	"beatbot/audio"
	"beatbot/discord"
	"beatbot/youtube"
	"github.com/bwmarrin/discordgo"
)

func newQueueAdmissionTestPlayer(t *testing.T, channelID string) *GuildPlayer {
	t.Helper()
	audioPlayer, err := audio.NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	channel := channelID
	playerCtx, playerCancel := context.WithCancel(context.Background())
	p := &GuildPlayer{
		GuildID:           "voice-readiness-test-guild",
		Player:            audioPlayer,
		VoiceChannelID:    &channel,
		VoiceConnection:   &discordgo.VoiceConnection{Ready: true, ChannelID: channelID},
		Queue:             &GuildQueue{notifications: make(chan QueueEvent, 16)},
		playbackState:     newPlaybackState(),
		SongHistory:       NewSongHistory(4),
		idleCheckStop:     make(chan struct{}),
		queueListenerStop: make(chan struct{}),
		loadListenerStop:  make(chan struct{}),
		playerCtx:         playerCtx,
		playerCancel:      playerCancel,
		resetFollowup:     func(*GuildQueueItemInteraction, string) {},
		userVoiceState: func(string, string) (*discord.VoiceState, error) {
			return &discord.VoiceState{ChannelID: channelID}, nil
		},
		voiceRecoveryDisconnect: func(*discordgo.VoiceConnection) error { return nil },
	}
	p.ttsWatcherStop = make(chan struct{})
	return p
}

func cleanupQueueAdmissionTestPlayer(t *testing.T, p *GuildPlayer) {
	t.Helper()
	t.Cleanup(func() {
		if p.playerCancel != nil {
			p.playerCancel()
		}
		p.stopIdleChecker()
		if p.queueListenerStop != nil {
			close(p.queueListenerStop)
		}
		if p.ttsWatcherStop != nil {
			close(p.ttsWatcherStop)
		}
		if p.Queue != nil && p.Queue.notifications != nil {
			close(p.Queue.notifications)
		}
		if p.voiceRecoveryCancel != nil {
			p.voiceRecoveryCancel()
		}
	})
}

func addWithAdmissionForTest(p *GuildPlayer, token QueueAdmissionToken, userID, videoID string) EnqueueResult {
	return p.AddWithAdmission(context.Background(), token, youtube.VideoResponse{VideoID: videoID, Title: videoID}, userID, "interaction-token", "app", nil)
}

func TestAddWithAdmissionAcceptsVerifiedReadyConnection(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	token, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}

	result := addWithAdmissionForTest(p, token, "user", "song-a")
	if !result.Accepted || result.Rejection != "" {
		t.Fatalf("AddWithAdmission result = %+v, want accepted", result)
	}
	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0].Video.VideoID != "song-a" {
		t.Fatalf("queue after accepted admission = %+v, want song-a", got)
	}
}

func TestAddWithAdmissionRejectsTokenAfterConnectionReplacement(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	token, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}

	// Simulate the same-channel connection being replaced after readiness was
	// checked. The lifecycle generation and channel are unchanged; exact
	// connection identity must still fence the old token.
	replacement := &discordgo.VoiceConnection{Ready: true, ChannelID: "voice-a"}
	p.VoiceChannelMutex.Lock()
	p.VoiceConnection = replacement
	p.VoiceChannelMutex.Unlock()

	result := addWithAdmissionForTest(p, token, "user", "song-stale")
	if result.Accepted || result.Rejection != EnqueueRejectedStaleAdmission {
		t.Fatalf("AddWithAdmission result = %+v, want stale-readiness rejection", result)
	}
	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("stale token inserted queue items: %+v", got)
	}
}

func TestAddWithAdmissionAcceptsAppStateWhenSDKConnectionNotReady(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	p.Player.SetPlaying(true)
	existing := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "already-queued", Title: "already queued"}}
	p.Queue.Items = []*GuildQueueItem{existing}
	p.playbackState.SetCurrent(SongInfo{Title: "current song", VideoID: "current-id"})
	beforeCurrent := p.playbackState.Current()
	beforeEpoch := p.playbackEpoch.Load()
	vc := p.VoiceConnection
	vc.Lock()
	vc.Ready = false
	vc.Unlock()

	joinCalls := 0
	p.userVoiceJoin = func(string) (*discordgo.VoiceConnection, error) {
		joinCalls++
		return nil, nil
	}
	token, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}
	result := addWithAdmissionForTest(p, token, "user", "song-not-ready")
	if !result.Accepted || result.Rejection != "" {
		t.Fatalf("AddWithAdmission result = %+v, want app-owned queue insertion accepted", result)
	}
	if joinCalls != 0 {
		t.Fatalf("userVoiceJoin called %d times, want no join for same-channel busy admission", joinCalls)
	}
	if got := p.playbackEpoch.Load(); got != beforeEpoch {
		t.Fatalf("playback epoch changed from %d to %d during queue-only admission", beforeEpoch, got)
	}
	if got := p.playbackState.Current(); got == nil || beforeCurrent == nil || got.Title != beforeCurrent.Title || got.VideoID != beforeCurrent.VideoID {
		t.Fatalf("current playback state changed during queue-only admission: got %+v, before %+v", got, beforeCurrent)
	}
	if got := p.GetQueueSnapshot(); len(got) != 2 || got[0].Video.VideoID != "already-queued" || got[1].Video.VideoID != "song-not-ready" {
		t.Fatalf("queue after admission with SDK Ready=false = %+v, want existing plus inserted item", got)
	}
	vc.RLock()
	stillNotReady := !vc.Ready
	vc.RUnlock()
	if !stillNotReady {
		t.Fatal("queue-only admission changed the SDK connection Ready field")
	}
}

func TestAddWithAdmissionRejectsTokenAfterSameChannelRecovery(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	oldToken, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}
	recovered := &discordgo.VoiceConnection{Ready: true, ChannelID: "voice-a"}
	p.configureVoiceRecovery(1)
	p.voiceRecoveryJoin = func(channelID string) (*discordgo.VoiceConnection, error) {
		if channelID != "voice-a" {
			t.Fatalf("recovery requested channel %q, want voice-a", channelID)
		}
		return recovered, nil
	}
	p.recoverVoiceForEpoch(p.playbackEpoch.Load())

	p.VoiceChannelMutex.RLock()
	gotConnection := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if gotConnection != recovered {
		t.Fatalf("recovery connection = %p, want %p", gotConnection, recovered)
	}
	newToken, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission after recovery: %v", err)
	}
	if newToken.connection != recovered {
		t.Fatal("fresh readiness token is not bound to recovered connection")
	}
	if result := addWithAdmissionForTest(p, oldToken, "user", "song-stale"); result.Accepted || result.Rejection != EnqueueRejectedStaleAdmission {
		t.Fatalf("old same-channel token result = %+v, want stale-readiness rejection", result)
	}
	if result := addWithAdmissionForTest(p, newToken, "user", "song-current"); !result.Accepted {
		t.Fatalf("fresh post-recovery token was rejected: %+v", result)
	}
}

func TestAddWithAdmissionRejectsWhileResetOwnsQueueMutex(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	cleanupQueueAdmissionTestPlayer(t, p)
	token, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}

	p.Queue.Mutex.Lock()
	resetDone := make(chan struct{})
	go func() {
		p.Reset(context.Background(), &GuildQueueItemInteraction{})
		close(resetDone)
	}()
	waitForResetGate(t, p)

	addDone := make(chan EnqueueResult, 1)
	go func() { addDone <- addWithAdmissionForTest(p, token, "user", "song-during-reset") }()
	select {
	case result := <-addDone:
		if result.Accepted || result.Rejection != EnqueueRejectedResetInProgress {
			p.Queue.Mutex.Unlock()
			t.Fatalf("AddWithAdmission result during reset = %+v, want reset-in-progress rejection", result)
		}
	case <-time.After(time.Second):
		p.Queue.Mutex.Unlock()
		t.Fatal("AddWithAdmission waited on Queue.Mutex instead of rejecting at the reset gate")
	}
	p.Queue.Mutex.Unlock()
	select {
	case <-resetDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Reset did not finish after Queue.Mutex was released")
	}
}

func TestAcceptedAdmissionMayBeClearedByLaterReset(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	cleanupQueueAdmissionTestPlayer(t, p)
	token, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}
	if result := addWithAdmissionForTest(p, token, "user", "song-accepted"); !result.Accepted {
		t.Fatalf("AddWithAdmission result = %+v, want accepted", result)
	}
	if got := p.GetQueueSnapshot(); len(got) != 1 {
		t.Fatalf("queue before Reset has %d item(s), want 1", len(got))
	}

	p.Reset(context.Background(), &GuildQueueItemInteraction{})
	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("queue after later Reset = %+v, want empty", got)
	}
}

func TestAddWithAdmissionRejectsTokenAfterResetCompletes(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	cleanupQueueAdmissionTestPlayer(t, p)
	token, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}
	p.Reset(context.Background(), &GuildQueueItemInteraction{})

	result := addWithAdmissionForTest(p, token, "user", "song-after-reset")
	if result.Accepted || result.Rejection != EnqueueRejectedStaleAdmission {
		t.Fatalf("AddWithAdmission after completed Reset = %+v, want stale-readiness rejection", result)
	}
	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("old readiness token inserted after Reset: %+v", got)
	}
}

func TestOlderQueueAdmissionLookupCannotSupersedeNewerJoin(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "unused")
	p.VoiceConnection = nil
	p.VoiceChannelID = nil
	aLookupStarted := make(chan struct{})
	releaseALookup := make(chan struct{})
	p.userVoiceState = func(userID, _ string) (*discord.VoiceState, error) {
		if userID == "user-a" {
			close(aLookupStarted)
			<-releaseALookup
			return &discord.VoiceState{ChannelID: "voice-a"}, nil
		}
		return &discord.VoiceState{ChannelID: "voice-b"}, nil
	}
	p.userVoiceJoin = func(channelID string) (*discordgo.VoiceConnection, error) {
		return &discordgo.VoiceConnection{Ready: true, ChannelID: channelID}, nil
	}

	type readinessOutcome struct {
		token QueueAdmissionToken
		err   error
	}
	aDone := make(chan readinessOutcome, 1)
	go func() {
		token, err := p.PrepareQueueAdmission("user-a")
		aDone <- readinessOutcome{token: token, err: err}
	}()
	select {
	case <-aLookupStarted:
	case <-time.After(time.Second):
		t.Fatal("user A did not reach the blocked voice-state lookup")
	}

	bToken, err := p.PrepareQueueAdmission("user-b")
	if err != nil {
		t.Fatalf("user B PrepareQueueAdmission: %v", err)
	}
	close(releaseALookup)
	var a readinessOutcome
	select {
	case a = <-aDone:
	case <-time.After(time.Second):
		t.Fatal("older user A request did not settle after releasing its lookup")
	}
	if a.err == nil {
		t.Fatal("older user A request unexpectedly obtained readiness after user B superseded its baseline")
	}
	if a.token.connection != nil {
		t.Fatal("older user A request returned a readiness token after it was superseded")
	}
	if result := addWithAdmissionForTest(p, bToken, "user-b", "song-b"); !result.Accepted {
		t.Fatalf("user B's superseding token was rejected: %+v", result)
	}
	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0].Video.VideoID != "song-b" {
		t.Fatalf("queue after superseded lookup = %+v, want only song-b", got)
	}
}

func TestAddLinearizesBeforeConcurrentResetThenResetClearsQueue(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	cleanupQueueAdmissionTestPlayer(t, p)
	token, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}

	// Hold the final queue commit while AddWithAdmission acquires its lifecycle
	// locks. Reset must wait behind that commit; once released, Add is accepted
	// and the later Reset clears the queue.
	p.Queue.Mutex.Lock()
	addDone := make(chan EnqueueResult, 1)
	go func() { addDone <- addWithAdmissionForTest(p, token, "user", "song-before-reset") }()
	waitForAdmissionLocksHeld(t, p)
	resetDone := make(chan struct{})
	go func() {
		p.Reset(context.Background(), &GuildQueueItemInteraction{})
		close(resetDone)
	}()
	p.Queue.Mutex.Unlock()
	result := receiveEnqueueResult(t, addDone)
	if !result.Accepted {
		t.Fatalf("AddWithAdmission result = %+v, want accepted before Reset", result)
	}
	select {
	case <-resetDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Reset did not finish after the admission commit")
	}
	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("queue after post-commit Reset = %+v, want empty", got)
	}
}

func waitForResetGate(t *testing.T, p *GuildPlayer) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		p.voiceLifecycleMu.Lock()
		resetting := p.resetInProgress
		p.voiceLifecycleMu.Unlock()
		if resetting {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("Reset did not close the readiness gate")
		case <-ticker.C:
		}
	}
}

func waitForAdmissionLocksHeld(t *testing.T, p *GuildPlayer) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		eventsHeld := !p.playbackEventsMu.TryLock()
		if !eventsHeld {
			p.playbackEventsMu.Unlock()
		}
		lifecycleHeld := !p.voiceLifecycleMu.TryLock()
		if !lifecycleHeld {
			p.voiceLifecycleMu.Unlock()
		}
		if eventsHeld && lifecycleHeld {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("AddWithAdmission did not acquire both admission locks")
		case <-ticker.C:
		}
	}
}

func receiveEnqueueResult(t *testing.T, result <-chan EnqueueResult) EnqueueResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(2 * time.Second):
		t.Fatal("AddWithAdmission did not return")
		return EnqueueResult{}
	}
}
