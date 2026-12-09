package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"beatbot/discord"
	"beatbot/youtube"
	"github.com/bwmarrin/discordgo"
)

func TestBusyCrossChannelAdmissionKeepsBotChannelAndQueueParity(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	p.Player.SetPlaying(true)
	p.Queue.Items = []*GuildQueueItem{{Video: youtube.VideoResponse{VideoID: "existing", Title: "existing"}}}
	p.userVoiceState = func(string, string) (*discord.VoiceState, error) {
		return &discord.VoiceState{ChannelID: "voice-b"}, nil
	}
	joinCalls := 0
	p.userVoiceJoin = func(string) (*discordgo.VoiceConnection, error) {
		joinCalls++
		return nil, nil
	}
	beforeEpoch := p.playbackEpoch.Load()

	token, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}
	if token.channelID != "voice-a" || token.requestedChannelID != "voice-b" {
		t.Fatalf("token channels = app %q, requester %q; want voice-a / voice-b", token.channelID, token.requestedChannelID)
	}
	if result := addWithAdmissionForTest(p, token, "user", "song-b"); !result.Accepted {
		t.Fatalf("AddWithAdmission for busy cross-channel requester = %+v, want accepted", result)
	}
	if joinCalls != 0 {
		t.Fatalf("userVoiceJoin called %d times, want no channel move while busy", joinCalls)
	}
	if got := p.playbackEpoch.Load(); got != beforeEpoch {
		t.Fatalf("playback epoch changed from %d to %d while preserving busy channel", beforeEpoch, got)
	}
	p.VoiceChannelMutex.RLock()
	gotChannel := p.VoiceChannelID
	gotConnection := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if gotChannel == nil || *gotChannel != "voice-a" || gotConnection == nil {
		t.Fatalf("busy bot voice owner changed: channel=%v connection=%p", gotChannel, gotConnection)
	}
	if got := p.GetQueueSnapshot(); len(got) != 2 || got[0].Video.VideoID != "existing" || got[1].Video.VideoID != "song-b" {
		t.Fatalf("queue after busy cross-channel admission = %+v, want existing item then song-b", got)
	}
}

func TestIdleBotJoinsRequesterChannelBeforeQueueAdmission(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	joinCalls := 0
	p.userVoiceState = func(string, string) (*discord.VoiceState, error) {
		return &discord.VoiceState{ChannelID: "voice-b"}, nil
	}
	p.userVoiceJoin = func(channelID string) (*discordgo.VoiceConnection, error) {
		joinCalls++
		if channelID != "voice-b" {
			t.Fatalf("join channel = %q, want voice-b", channelID)
		}
		return &discordgo.VoiceConnection{Ready: true, ChannelID: channelID}, nil
	}
	beforeEpoch := p.playbackEpoch.Load()

	token, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}
	if joinCalls != 1 {
		t.Fatalf("userVoiceJoin called %d times, want exactly once", joinCalls)
	}
	if token.channelID != "voice-b" || token.requestedChannelID != "voice-b" {
		t.Fatalf("token channels = app %q, requester %q; want voice-b / voice-b", token.channelID, token.requestedChannelID)
	}
	if got := p.playbackEpoch.Load(); got == beforeEpoch {
		t.Fatal("actual idle channel move did not advance the playback epoch")
	}
	if result := addWithAdmissionForTest(p, token, "user", "song-b"); !result.Accepted {
		t.Fatalf("AddWithAdmission after idle join = %+v, want accepted", result)
	}
	p.VoiceChannelMutex.RLock()
	gotChannel := p.VoiceChannelID
	gotConnection := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if gotChannel == nil || *gotChannel != "voice-b" || gotConnection == nil {
		t.Fatalf("bot did not move to requester channel: channel=%v connection=%p", gotChannel, gotConnection)
	}
}

func TestRequesterMoveAfterVoiceLookupUsesCapturedQueueAdmissionSnapshot(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	requesterChannel := "voice-a"
	snapshotRead := make(chan struct{})
	releaseLookup := make(chan struct{})
	p.userVoiceState = func(string, string) (*discord.VoiceState, error) {
		snapshot := requesterChannel
		close(snapshotRead)
		<-releaseLookup
		return &discord.VoiceState{ChannelID: snapshot}, nil
	}

	type outcome struct {
		token QueueAdmissionToken
		err   error
	}
	resultCh := make(chan outcome, 1)
	go func() {
		token, err := p.PrepareQueueAdmission("user")
		resultCh <- outcome{token: token, err: err}
	}()
	select {
	case <-snapshotRead:
	case <-time.After(time.Second):
		t.Fatal("voice lookup did not capture the initial requester channel")
	}
	requesterChannel = "voice-b" // move after the lookup has captured voice-a
	close(releaseLookup)
	var result outcome
	select {
	case result = <-resultCh:
	case <-time.After(time.Second):
		t.Fatal("PrepareQueueAdmission did not finish after lookup release")
	}
	if result.err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", result.err)
	}
	if result.token.requestedChannelID != "voice-a" || result.token.channelID != "voice-a" {
		t.Fatalf("admission snapshot channels = requester %q, app %q; want voice-a / voice-a", result.token.requestedChannelID, result.token.channelID)
	}
	if enqueue := addWithAdmissionForTest(p, result.token, "user", "snapshot-song"); !enqueue.Accepted {
		t.Fatalf("captured point-in-time admission was rejected after requester moved: %+v", enqueue)
	}
	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0].Video.VideoID != "snapshot-song" {
		t.Fatalf("queue after requester post-snapshot move = %+v, want snapshot-song", got)
	}
}

func TestQueueAdmissionTokenCannotBeReusedByAnotherPlayer(t *testing.T) {
	owner := newQueueAdmissionTestPlayer(t, "voice-a")
	other := newQueueAdmissionTestPlayer(t, "voice-a")
	other.GuildID = owner.GuildID
	other.VoiceConnection = owner.VoiceConnection
	otherChannel := "voice-a"
	other.VoiceChannelID = &otherChannel

	token, err := owner.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}
	result := addWithAdmissionForTest(other, token, "user", "foreign-song")
	if result.Accepted || result.Rejection != EnqueueRejectedStaleAdmission {
		t.Fatalf("cross-player AddWithAdmission result = %+v, want stale-admission rejection", result)
	}
	if got := other.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("foreign token changed another player's queue: %+v", got)
	}
}

func TestPrepareQueueAdmissionRejectsAppOwnedTransition(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	beforeEpoch := p.playbackEpoch.Load()
	operation, acquired := p.acquireVoiceOperation(context.Background(), false)
	if !acquired {
		t.Fatal("failed to acquire test voice operation")
	}
	defer p.releaseVoiceOperation(operation)

	if _, err := p.PrepareQueueAdmission("user"); !errors.Is(err, ErrVoiceTransitionInProgress) {
		t.Fatalf("PrepareQueueAdmission during app transition error = %v, want ErrVoiceTransitionInProgress", err)
	}
	if got := p.playbackEpoch.Load(); got != beforeEpoch {
		t.Fatalf("playback epoch changed from %d to %d during rejected app transition", beforeEpoch, got)
	}
	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("app transition rejection changed queue: %+v", got)
	}
}

func TestPrepareQueueAdmissionDoesNotWaitForSDKVoiceLock(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	p.Player.SetPlaying(true)
	p.Queue.Items = []*GuildQueueItem{{Video: youtube.VideoResponse{VideoID: "already-queued"}}}
	vc := p.VoiceConnection
	beforeEpoch := p.playbackEpoch.Load()
	joinCalls := 0
	p.userVoiceJoin = func(string) (*discordgo.VoiceConnection, error) {
		joinCalls++
		return nil, nil
	}

	vc.Lock()
	locked := true
	defer func() {
		if locked {
			vc.Unlock()
		}
	}()
	type outcome struct {
		token QueueAdmissionToken
		err   error
	}
	resultCh := make(chan outcome, 1)
	go func() {
		token, err := p.PrepareQueueAdmission("user")
		resultCh <- outcome{token: token, err: err}
	}()
	var result outcome
	select {
	case result = <-resultCh:
	case <-time.After(time.Second):
		vc.Unlock()
		locked = false
		select {
		case <-resultCh:
		case <-time.After(time.Second):
			t.Fatal("PrepareQueueAdmission goroutine remained stuck after SDK lock release")
		}
		t.Fatal("PrepareQueueAdmission waited on SDK VoiceConnection lock")
	}
	vc.Unlock()
	locked = false
	if result.err != nil {
		t.Fatalf("PrepareQueueAdmission under SDK lock: %v", result.err)
	}
	if result.token.connection != vc {
		t.Fatal("PrepareQueueAdmission returned token for a different app-owned connection")
	}
	if joinCalls != 0 {
		t.Fatalf("userVoiceJoin called %d times while preparing under SDK lock", joinCalls)
	}
	if got := p.playbackEpoch.Load(); got != beforeEpoch {
		t.Fatalf("playback epoch changed from %d to %d during stable preparation", beforeEpoch, got)
	}
}

func TestAddWithAdmissionDoesNotWaitForSDKVoiceLock(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	token, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}
	vc := p.VoiceConnection
	vc.Lock()
	locked := true
	defer func() {
		if locked {
			vc.Unlock()
		}
	}()
	resultCh := make(chan EnqueueResult, 1)
	go func() { resultCh <- addWithAdmissionForTest(p, token, "user", "sdk-lock-song") }()
	select {
	case result := <-resultCh:
		if !result.Accepted {
			t.Fatalf("AddWithAdmission under SDK lock = %+v, want accepted", result)
		}
	case <-time.After(time.Second):
		vc.Unlock()
		locked = false
		select {
		case <-resultCh:
		case <-time.After(time.Second):
			t.Fatal("AddWithAdmission goroutine remained stuck after SDK lock release")
		}
		t.Fatal("AddWithAdmission waited on SDK VoiceConnection lock")
	}
	vc.Unlock()
	locked = false
	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0].Video.VideoID != "sdk-lock-song" {
		t.Fatalf("queue after SDK-lock-held admission = %+v, want sdk-lock-song", got)
	}
}
