package controller

import (
	"context"
	"testing"
	"time"

	"beatbot/discord"
	"beatbot/youtube"
	"github.com/bwmarrin/discordgo"
)

func newVoiceReadinessTestPlayer(channelID string) *GuildPlayer {
	channel := channelID
	playerCtx, playerCancel := context.WithCancel(context.Background())
	p := &GuildPlayer{
		GuildID:           "voice-readiness-test-guild",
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

func cleanupVoiceReadinessTestPlayer(t *testing.T, p *GuildPlayer) {
	t.Helper()
	t.Cleanup(func() {
		if p.playerCancel != nil {
			p.playerCancel()
		}
		if p.idleCheckStop != nil {
			close(p.idleCheckStop)
		}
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

func addWithReadinessForTest(p *GuildPlayer, token VoiceReadinessToken, userID, videoID string) EnqueueResult {
	return p.AddWithReadiness(context.Background(), token, youtube.VideoResponse{VideoID: videoID, Title: videoID}, userID, "interaction-token", "app", nil)
}

func TestAddWithReadinessAcceptsVerifiedReadyConnection(t *testing.T) {
	p := newVoiceReadinessTestPlayer("voice-a")
	token, err := p.EnsureVoiceReady("user")
	if err != nil {
		t.Fatalf("EnsureVoiceReady: %v", err)
	}

	result := addWithReadinessForTest(p, token, "user", "song-a")
	if !result.Accepted || result.Rejection != "" {
		t.Fatalf("AddWithReadiness result = %+v, want accepted", result)
	}
	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0].Video.VideoID != "song-a" {
		t.Fatalf("queue after accepted admission = %+v, want song-a", got)
	}
}

func TestAddWithReadinessRejectsTokenAfterConnectionReplacement(t *testing.T) {
	p := newVoiceReadinessTestPlayer("voice-a")
	token, err := p.EnsureVoiceReady("user")
	if err != nil {
		t.Fatalf("EnsureVoiceReady: %v", err)
	}

	// Simulate the same-channel connection being replaced after readiness was
	// checked. The lifecycle generation and channel are unchanged; exact
	// connection identity must still fence the old token.
	replacement := &discordgo.VoiceConnection{Ready: true, ChannelID: "voice-a"}
	p.VoiceChannelMutex.Lock()
	p.VoiceConnection = replacement
	p.VoiceChannelMutex.Unlock()

	result := addWithReadinessForTest(p, token, "user", "song-stale")
	if result.Accepted || result.Rejection != EnqueueRejectedStaleReadiness {
		t.Fatalf("AddWithReadiness result = %+v, want stale-readiness rejection", result)
	}
	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("stale token inserted queue items: %+v", got)
	}
}

func TestAddWithReadinessRejectsTokenWhenConnectionIsNoLongerReady(t *testing.T) {
	p := newVoiceReadinessTestPlayer("voice-a")
	token, err := p.EnsureVoiceReady("user")
	if err != nil {
		t.Fatalf("EnsureVoiceReady: %v", err)
	}
	p.VoiceConnection.Lock()
	p.VoiceConnection.Ready = false
	p.VoiceConnection.Unlock()

	result := addWithReadinessForTest(p, token, "user", "song-not-ready")
	if result.Accepted || result.Rejection != EnqueueRejectedStaleReadiness {
		t.Fatalf("AddWithReadiness result = %+v, want stale-readiness rejection", result)
	}
	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("unready connection token inserted queue items: %+v", got)
	}
}

func TestAddWithReadinessRejectsTokenAfterSameChannelRecovery(t *testing.T) {
	p := newVoiceReadinessTestPlayer("voice-a")
	oldToken, err := p.EnsureVoiceReady("user")
	if err != nil {
		t.Fatalf("EnsureVoiceReady: %v", err)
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
	newToken, err := p.EnsureVoiceReady("user")
	if err != nil {
		t.Fatalf("EnsureVoiceReady after recovery: %v", err)
	}
	if newToken.connection != recovered {
		t.Fatal("fresh readiness token is not bound to recovered connection")
	}
	if result := addWithReadinessForTest(p, oldToken, "user", "song-stale"); result.Accepted || result.Rejection != EnqueueRejectedStaleReadiness {
		t.Fatalf("old same-channel token result = %+v, want stale-readiness rejection", result)
	}
	if result := addWithReadinessForTest(p, newToken, "user", "song-current"); !result.Accepted {
		t.Fatalf("fresh post-recovery token was rejected: %+v", result)
	}
}

func TestAddWithReadinessRejectsWhileResetOwnsQueueMutex(t *testing.T) {
	p := newVoiceReadinessTestPlayer("voice-a")
	cleanupVoiceReadinessTestPlayer(t, p)
	token, err := p.EnsureVoiceReady("user")
	if err != nil {
		t.Fatalf("EnsureVoiceReady: %v", err)
	}

	p.Queue.Mutex.Lock()
	resetDone := make(chan struct{})
	go func() {
		p.Reset(context.Background(), &GuildQueueItemInteraction{})
		close(resetDone)
	}()
	waitForResetGate(t, p)

	addDone := make(chan EnqueueResult, 1)
	go func() { addDone <- addWithReadinessForTest(p, token, "user", "song-during-reset") }()
	select {
	case result := <-addDone:
		if result.Accepted || result.Rejection != EnqueueRejectedResetInProgress {
			p.Queue.Mutex.Unlock()
			t.Fatalf("AddWithReadiness result during reset = %+v, want reset-in-progress rejection", result)
		}
	case <-time.After(time.Second):
		p.Queue.Mutex.Unlock()
		t.Fatal("AddWithReadiness waited on Queue.Mutex instead of rejecting at the reset gate")
	}
	p.Queue.Mutex.Unlock()
	select {
	case <-resetDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Reset did not finish after Queue.Mutex was released")
	}
}

func TestAcceptedAdmissionMayBeClearedByLaterReset(t *testing.T) {
	p := newVoiceReadinessTestPlayer("voice-a")
	cleanupVoiceReadinessTestPlayer(t, p)
	token, err := p.EnsureVoiceReady("user")
	if err != nil {
		t.Fatalf("EnsureVoiceReady: %v", err)
	}
	if result := addWithReadinessForTest(p, token, "user", "song-accepted"); !result.Accepted {
		t.Fatalf("AddWithReadiness result = %+v, want accepted", result)
	}
	if got := p.GetQueueSnapshot(); len(got) != 1 {
		t.Fatalf("queue before Reset has %d item(s), want 1", len(got))
	}

	p.Reset(context.Background(), &GuildQueueItemInteraction{})
	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("queue after later Reset = %+v, want empty", got)
	}
}

func TestAddWithReadinessRejectsTokenAfterResetCompletes(t *testing.T) {
	p := newVoiceReadinessTestPlayer("voice-a")
	cleanupVoiceReadinessTestPlayer(t, p)
	token, err := p.EnsureVoiceReady("user")
	if err != nil {
		t.Fatalf("EnsureVoiceReady: %v", err)
	}
	p.Reset(context.Background(), &GuildQueueItemInteraction{})

	result := addWithReadinessForTest(p, token, "user", "song-after-reset")
	if result.Accepted || result.Rejection != EnqueueRejectedStaleReadiness {
		t.Fatalf("AddWithReadiness after completed Reset = %+v, want stale-readiness rejection", result)
	}
	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("old readiness token inserted after Reset: %+v", got)
	}
}

func TestOlderVoiceReadinessLookupCannotSupersedeNewerJoin(t *testing.T) {
	p := newVoiceReadinessTestPlayer("unused")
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
		token VoiceReadinessToken
		err   error
	}
	aDone := make(chan readinessOutcome, 1)
	go func() {
		token, err := p.EnsureVoiceReady("user-a")
		aDone <- readinessOutcome{token: token, err: err}
	}()
	select {
	case <-aLookupStarted:
	case <-time.After(time.Second):
		t.Fatal("user A did not reach the blocked voice-state lookup")
	}

	bToken, err := p.EnsureVoiceReady("user-b")
	if err != nil {
		t.Fatalf("user B EnsureVoiceReady: %v", err)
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
	if result := addWithReadinessForTest(p, bToken, "user-b", "song-b"); !result.Accepted {
		t.Fatalf("user B's superseding token was rejected: %+v", result)
	}
	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0].Video.VideoID != "song-b" {
		t.Fatalf("queue after superseded lookup = %+v, want only song-b", got)
	}
}

func TestAddLinearizesBeforeConcurrentResetThenResetClearsQueue(t *testing.T) {
	p := newVoiceReadinessTestPlayer("voice-a")
	cleanupVoiceReadinessTestPlayer(t, p)
	token, err := p.EnsureVoiceReady("user")
	if err != nil {
		t.Fatalf("EnsureVoiceReady: %v", err)
	}

	// Hold the final queue commit while AddWithReadiness acquires its lifecycle
	// locks. Reset must wait behind that commit; once released, Add is accepted
	// and the later Reset clears the queue.
	p.Queue.Mutex.Lock()
	addDone := make(chan EnqueueResult, 1)
	go func() { addDone <- addWithReadinessForTest(p, token, "user", "song-before-reset") }()
	waitForAdmissionLocksHeld(t, p)
	resetDone := make(chan struct{})
	go func() {
		p.Reset(context.Background(), &GuildQueueItemInteraction{})
		close(resetDone)
	}()
	p.Queue.Mutex.Unlock()
	result := receiveEnqueueResult(t, addDone)
	if !result.Accepted {
		t.Fatalf("AddWithReadiness result = %+v, want accepted before Reset", result)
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
			t.Fatal("AddWithReadiness did not acquire both admission locks")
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
		t.Fatal("AddWithReadiness did not return")
		return EnqueueResult{}
	}
}
