package controller

import (
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func TestTokenAdmissionBeforeIdleCheckMakesIdleCheckerAbort(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	cleanupQueueAdmissionTestPlayer(t, p)
	token, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}
	if result := addWithAdmissionForTest(p, token, "user", "queued-before-idle"); !result.Accepted {
		t.Fatalf("AddWithAdmission result = %+v, want accepted", result)
	}

	// Hold the same mutex used by the idle recheck. The checker acquires its
	// voiceOperation lease before blocking here, which gives the test a barrier
	// proving it is about to observe the committed queue item.
	p.Queue.Mutex.Lock()
	queueLocked := true
	defer func() {
		if queueLocked {
			p.Queue.Mutex.Unlock()
		}
	}()
	p.activityMu.Lock()
	p.LastActivityAt = time.Time{}
	p.activityMu.Unlock()
	p.idleCheckInterval = time.Millisecond
	emptyCheckObserved := make(chan struct{}, 1)
	p.afterIdleEmptyCheck = func() { emptyCheckObserved <- struct{}{} }
	p.startIdleChecker()
	waitForVoiceOperation(t, p)
	p.Queue.Mutex.Unlock()
	queueLocked = false
	waitForVoiceOperationReleased(t, p)

	p.stopIdleChecker()
	p.VoiceChannelMutex.RLock()
	gotConnection := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if gotConnection == nil {
		t.Fatal("idle checker disconnected after the queue had already accepted an item")
	}
	select {
	case <-emptyCheckObserved:
		t.Fatal("idle checker reported an empty queue after admission committed")
	default:
	}
	if got := p.GetQueueSnapshot(); len(got) != 1 || got[0].Video.VideoID != "queued-before-idle" {
		t.Fatalf("queue after idle check = %+v, want accepted item retained", got)
	}
}

func TestIdleCheckLeaseRejectsTokenAdmissionUntilTeardownCompletes(t *testing.T) {
	p := newQueueAdmissionTestPlayer(t, "voice-a")
	cleanupQueueAdmissionTestPlayer(t, p)
	token, err := p.PrepareQueueAdmission("user")
	if err != nil {
		t.Fatalf("PrepareQueueAdmission: %v", err)
	}

	checkedEmpty := make(chan struct{})
	releaseTeardown := make(chan struct{})
	disconnected := make(chan struct{}, 1)
	released := false
	defer func() {
		if !released {
			close(releaseTeardown)
		}
	}()
	p.afterIdleEmptyCheck = func() {
		close(checkedEmpty)
		<-releaseTeardown
	}
	p.voiceRecoveryDisconnect = func(*discordgo.VoiceConnection) error {
		disconnected <- struct{}{}
		return nil
	}
	p.idleCheckInterval = time.Millisecond
	p.startIdleChecker()
	select {
	case <-checkedEmpty:
	case <-time.After(2 * time.Second):
		t.Fatal("idle checker did not reach its post-empty-check barrier")
	}

	// This exercises token-bound admission while idle owns voiceOperation.
	// Legacy Add has no readiness token and remains outside this assertion.
	result := addWithAdmissionForTest(p, token, "user", "song-during-idle-teardown")
	if result.Accepted || result.Rejection != EnqueueRejectedStaleAdmission {
		t.Fatalf("AddWithAdmission during idle teardown = %+v, want stale-admission rejection", result)
	}
	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("rejected admission changed queue before teardown release: %+v", got)
	}
	p.VoiceChannelMutex.RLock()
	stillConnected := p.VoiceConnection != nil
	p.VoiceChannelMutex.RUnlock()
	if !stillConnected {
		t.Fatal("idle checker disconnected before its deterministic barrier was released")
	}

	close(releaseTeardown)
	released = true
	select {
	case <-disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("idle teardown did not disconnect its captured voice connection")
	}
	waitForVoiceOperationReleased(t, p)
	p.stopIdleChecker()
	p.VoiceChannelMutex.RLock()
	gotConnection := p.VoiceConnection
	gotChannel := p.VoiceChannelID
	p.VoiceChannelMutex.RUnlock()
	if gotConnection != nil || gotChannel != nil {
		t.Fatalf("idle teardown left voice owner attached: connection=%p channel=%v", gotConnection, gotChannel)
	}
	if got := p.GetQueueSnapshot(); len(got) != 0 {
		t.Fatalf("queue after idle teardown = %+v, want empty", got)
	}
}

func waitForVoiceOperation(t *testing.T, p *GuildPlayer) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		p.voiceLifecycleMu.Lock()
		active := p.voiceOperation != nil
		p.voiceLifecycleMu.Unlock()
		if active {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("idle checker did not acquire its voiceOperation lease")
		case <-ticker.C:
		}
	}
}

func waitForVoiceOperationReleased(t *testing.T, p *GuildPlayer) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		p.voiceLifecycleMu.Lock()
		active := p.voiceOperation != nil
		p.voiceLifecycleMu.Unlock()
		if !active {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("idle checker did not release its voiceOperation lease")
		case <-ticker.C:
		}
	}
}
