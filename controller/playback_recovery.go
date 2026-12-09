package controller

import (
	"beatbot/youtube"
	"context"
	"errors"
	"time"

	"beatbot/audio"
)

func resolveStreamWhileQueued(ctx context.Context, stillQueued func() bool, resolve func(context.Context) (*youtube.YoutubeStream, error)) (*youtube.YoutubeStream, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !stillQueued() {
			return nil, context.Canceled
		}
		stream, err := resolve(ctx)
		if !errors.Is(err, youtube.ErrStreamBusy) {
			return stream, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !stillQueued() {
			return nil, context.Canceled
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// contextForPlaybackEpoch retains the epoch's cancellation even for a goroutine
// that has been admitted but has not entered the audio player yet.
func (p *GuildPlayer) contextForPlaybackEpoch(parent context.Context) (context.Context, context.CancelFunc) {
	p.playbackLoadsMu.Lock()
	defer p.playbackLoadsMu.Unlock()
	if parent == nil {
		parent = context.Background()
	}
	if p.playbackEpochCtx == nil {
		p.playbackEpochCtx, p.playbackEpochCancel = context.WithCancel(context.Background())
	}
	ctx, cancel := context.WithCancel(p.playbackEpochCtx)
	stop := context.AfterFunc(parent, cancel)
	if parent.Err() != nil {
		cancel()
	}
	return playbackContextValues{Context: ctx, values: parent}, func() { stop(); cancel() }
}

// invalidatePlaybackEpochLocked requires playbackEventsMu. Old completions can
// no longer mutate controller state, and admitted audio calls retain canceled
// contexts even if they were still waiting for the audio mutex.
func (p *GuildPlayer) invalidatePlaybackEpochLocked() {
	p.playbackRecovering.Store(true)
	p.idleAdvanceItem = nil
	p.idleAdvanceEpoch = 0
	p.playbackLoadsMu.Lock()
	p.playbackEpoch.Add(1)
	if p.playbackEpochCancel != nil {
		p.playbackEpochCancel()
	}
	p.playbackEpochCtx, p.playbackEpochCancel = context.WithCancel(context.Background())
	p.playbackLoads = nil
	p.playbackItemLoads = nil
	p.playbackLoadsMu.Unlock()
	p.radioStartMu.Lock()
	p.radioStartAnnouncement = nil
	p.radioStartGen++
	p.radioStartMu.Unlock()
}

// startTaggedLoad binds each result to a queue-item instance, not its VideoID.
// Two requests for the same video on opposite sides of reconnect cannot alias.
func (p *GuildPlayer) startTaggedLoad(parent context.Context, item *GuildQueueItem) {
	if item == nil || item.Stream == nil || p.Loader == nil || p.playbackRecovering.Load() {
		return
	}
	ctx, cancel := p.contextForPlaybackEpoch(parent)
	p.playbackLoadsMu.Lock()
	if p.playbackRecovering.Load() || ctx.Err() != nil {
		p.playbackLoadsMu.Unlock()
		cancel()
		return
	}
	if p.playbackLoads == nil {
		p.playbackLoads = make(map[uint64]*GuildQueueItem)
		p.playbackItemLoads = make(map[*GuildQueueItem]uint64)
	}
	if p.playbackItemLoads[item] != 0 {
		p.playbackLoadsMu.Unlock()
		cancel()
		return
	}
	p.playbackLoadSequence++
	id := p.playbackLoadSequence
	p.playbackLoads[id] = item
	p.playbackItemLoads[item] = id
	duration := item.Video.Duration
	if item.ProbedDuration > 0 {
		duration = item.ProbedDuration
	}
	job := audio.LoadJob{URL: item.Stream.StreamURL, VideoID: item.Video.VideoID, Title: item.Video.Title, Duration: duration, StartOffset: item.RecoveryOffset, PlaybackEpoch: p.playbackEpoch.Load(), LoadRequestID: id}
	p.playbackLoadsMu.Unlock()
	go func() { defer cancel(); p.Loader.Load(ctx, job) }()
}

// acceptTaggedLoad is called under playbackEventsMu. Untracked/obsolete work
// never attaches buffers or errors to a fresh same-video recovery queue item.
func (p *GuildPlayer) acceptTaggedLoad(event audio.PlaybackNotification) (*GuildQueueItem, int) {
	p.playbackLoadsMu.Lock()
	item := p.playbackLoads[event.LoadRequestID]
	if event.Event != audio.PlaybackLoading {
		delete(p.playbackLoads, event.LoadRequestID)
		delete(p.playbackItemLoads, item)
	}
	p.playbackLoadsMu.Unlock()
	if item == nil || event.PlaybackEpoch != p.playbackEpoch.Load() {
		return nil, -1
	}
	if event.LoadResult != nil && (event.LoadResult.LoadRequestID != event.LoadRequestID || event.LoadResult.PlaybackEpoch != event.PlaybackEpoch) {
		return nil, -1
	}
	index := p.getIndexForItem(item)
	if index < 0 {
		return nil, -1
	}
	return item, index
}

// Preserve tracing values without weakening synchronous epoch cancellation.
type playbackContextValues struct {
	context.Context
	values context.Context
}

func (c playbackContextValues) Value(key interface{}) interface{} { return c.values.Value(key) }

func (p *GuildPlayer) playNextForEpoch(epoch uint64) { p.prepareNextForEpoch(epoch, true) }
func (p *GuildPlayer) loadNextForEpoch(epoch uint64) { p.prepareNextForEpoch(epoch, false) }

// Waiting for a command's URL must not block recovery's transition lock.
func (p *GuildPlayer) prepareNextForEpoch(epoch uint64, play bool) {
	p.prepareNextForEpochInternal(epoch, play, false)
}

func (p *GuildPlayer) prepareNextForEpochInternal(epoch uint64, play, requireIdle bool) {
	if p.playbackRecovering.Load() || p.playbackEpoch.Load() != epoch {
		return
	}
	next := p.GetNext()
	if next != nil {
		p.ensureStreamResolution(next)
	}
	ready := next != nil && next.WaitForStreamURL()
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	if p.playbackRecovering.Load() || p.playbackEpoch.Load() != epoch {
		return
	}
	if p.GetNext() != next {
		if requireIdle && p.idleAdvanceItem == next && p.idleAdvanceEpoch == epoch {
			p.idleAdvanceItem = nil
		}
		return
	}
	if requireIdle && p.idleAdvanceItem != nil && p.idleAdvanceItem != next {
		p.idleAdvanceItem = nil
		return
	}
	if requireIdle && next != nil {
		p.idleAdvanceItem, p.idleAdvanceEpoch = next, epoch
	}
	if requireIdle && (p.playbackState == nil || p.Player == nil || p.playbackState.Current() != nil || p.Player.IsPlaying() || p.activePlaybackData != nil) {
		return
	}
	if next == nil {
		if play && p.playbackState != nil {
			p.playbackState.ClearCurrent()
		}
		return
	}
	if !ready {
		select {
		case <-next.streamReady:
			if p.removeHeadIfSame(next) && play {
				if requireIdle {
					p.idleAdvanceItem = nil
				}
				go p.prepareNextForEpochInternal(epoch, true, requireIdle)
			}
		default:
		}
		return
	}
	if next.LoadResult == nil {
		p.startTaggedLoad(next.Context, next)
	} else if play {
		if requireIdle {
			go p.playWithIdleGuard(next.Context, next.LoadResult, next)
		} else {
			go p.play(next.Context, next.LoadResult)
		}
	}
}

func (p *GuildPlayer) sendNowPlayingCardForEpoch(item *GuildQueueItem, epoch uint64) {
	p.sendNowPlayingCardWithEpoch(item, epoch)
}

// currentItemInEpoch is called under playbackEventsMu, never across HTTP.
func (p *GuildPlayer) currentItemInEpoch(item *GuildQueueItem, epoch uint64) bool {
	if p.playbackRecovering.Load() || p.playbackEpoch.Load() != epoch {
		return false
	}
	p.currentItemMutex.RLock()
	defer p.currentItemMutex.RUnlock()
	return p.CurrentItem == item
}

// Acquisition is bounded because legacy card cleanup may still be waiting on
// Discord. Failure is closed: recovery never publishes over an unsettled state.
func (p *GuildPlayer) lockPlaybackEvents(ctx context.Context) bool {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return false
		}
		if p.playbackEventsMu.TryLock() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// The explicit transport failure event is sufficient evidence even after the
// audio invocation exited or while paused. Monitor and event admissions share
// the same lifecycle gate, so they cannot initiate competing retries.
func (p *GuildPlayer) recoverVoiceForEpoch(epoch uint64) {
	// Admission needs only the lifecycle lock: epoch changes also hold it.
	// Claim ownership before waiting on transitions, so a timeout has a retry owner.
	p.voiceLifecycleMu.Lock()
	if p.playbackEpoch.Load() != epoch || p.playbackRecovering.Load() || !p.voiceRecoveryEnabled || p.voiceRecoveryCtx == nil || p.voiceRecoveryActive {
		p.voiceLifecycleMu.Unlock()
		return
	}
	p.voiceRecoveryActive = true
	// A token belongs to the connection that was ready before recovery began.
	// Invalidate it immediately, including if discordgo reuses the same
	// VoiceConnection pointer/channel when recovery rejoins.
	p.voiceLifecycleGeneration++
	ctx := p.voiceRecoveryCtx
	exhausted := p.reconnectAttempts >= p.maxReconnectAttempts
	if !exhausted {
		p.reconnectAttempts++
	}
	p.voiceLifecycleMu.Unlock()
	if exhausted {
		p.handleVoiceRecoveryFailure(ctx)
		return
	}
	p.runVoiceRecovery(ctx)
}

// Keep ownership throughout bounded retries, including transition contention.
// A later user join/reset cancels ctx and prevents every retry/failure effect.
func (p *GuildPlayer) retryVoiceRecovery(ctx context.Context) {
	p.retryVoiceRecoveryWithOwnership(ctx, false)
}

// retryVoiceRecoveryOwned is used from runVoiceRecovery while it holds the
// voice I/O operation lease.
func (p *GuildPlayer) retryVoiceRecoveryOwned(ctx context.Context) {
	p.retryVoiceRecoveryWithOwnership(ctx, true)
}

func (p *GuildPlayer) retryVoiceRecoveryWithOwnership(ctx context.Context, operationHeld bool) {
	p.voiceLifecycleMu.Lock()
	if !p.ownsVoiceRecoveryLocked(ctx) {
		p.voiceLifecycleMu.Unlock()
		return
	}
	attempt := p.reconnectAttempts
	exhausted := attempt >= p.maxReconnectAttempts
	p.voiceLifecycleMu.Unlock()
	if exhausted {
		if operationHeld {
			p.handleVoiceRecoveryFailureOwned(ctx)
		} else {
			p.handleVoiceRecoveryFailure(ctx)
		}
		return
	}
	go func() {
		timer := time.NewTimer(time.Duration(attempt*2) * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if _, ok := p.nextVoiceRecoveryAttempt(ctx); ok {
			p.runVoiceRecovery(ctx)
		} else {
			p.handleVoiceRecoveryFailure(ctx)
		}
	}()
}

// Only a failed operation that still owns the exact join generation may reopen
// admissions. A later successful join, teardown or recovery owns its own gate.
func (p *GuildPlayer) finishFailedUserVoiceJoin(generation uint64) {
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	if p.voiceLifecycleGeneration == generation && !p.resetInProgress && !p.voiceRecoveryEnabled && !p.voiceRecoveryActive {
		p.playbackRecovering.Store(false)
	}
}

func queuedByUserID(item *GuildQueueItem) string {
	if item != nil && item.Interaction != nil {
		return item.Interaction.UserID
	}
	return ""
}

func (p *GuildPlayer) cachedGuildName() string {
	if p.Discord != nil && p.Discord.State != nil {
		if guild, err := p.Discord.State.Guild(p.GuildID); err == nil {
			return guild.Name
		}
	}
	return p.GuildID
}

func (p *GuildPlayer) syncNextFromQueueForEpoch(epoch uint64) {
	item := p.GetNext()
	queuedBy := p.resolveQueuedBy(item) // DB/Discord lookup outside transition lock
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	if p.playbackRecovering.Load() || p.playbackEpoch.Load() != epoch || p.GetNext() != item {
		return
	}
	if item == nil {
		p.playbackState.ClearNext()
		return
	}
	if next := p.playbackState.Next(); next != nil && next.VideoID == item.Video.VideoID && next.IsRadioPick == item.IsRadioPick && next.QueuedBy == queuedBy {
		return
	}
	p.playbackState.SetNext(&SongInfo{Title: item.Video.Title, VideoID: item.Video.VideoID, IsRadioPick: item.IsRadioPick, QueuedBy: queuedBy, ChannelName: item.Video.ChannelName})
}

// Intent sequence is assigned synchronously by the serialized event handler.
func (p *GuildPlayer) queueSpeakingIntentLocked(speaking bool, epoch uint64) {
	seq := p.speakingSequence.Add(1)
	go p.applySpeakingIntent(speaking, epoch, seq)
}

func (p *GuildPlayer) speakOnVCForEpoch(speaking bool, epoch uint64) {
	p.playbackEventsMu.Lock()
	p.queueSpeakingIntentLocked(speaking, epoch)
	p.playbackEventsMu.Unlock()
}

func (p *GuildPlayer) applySpeakingIntent(speaking bool, epoch, seq uint64) {
	// Network calls are serialized independently; an old false either finishes
	// before a newer true, or is discarded before it can write afterward.
	p.speakingSendMu.Lock()
	defer p.speakingSendMu.Unlock()
	p.playbackEventsMu.Lock()
	if p.playbackRecovering.Load() || p.playbackEpoch.Load() != epoch || p.speakingSequence.Load() != seq {
		p.playbackEventsMu.Unlock()
		return
	}
	p.VoiceChannelMutex.RLock()
	vc := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	p.playbackEventsMu.Unlock()
	if vc != nil {
		if p.voiceSpeaking != nil {
			_ = p.voiceSpeaking(vc, speaking)
		} else {
			_ = vc.Speaking(speaking)
		}
	}
}

func (p *GuildPlayer) refreshStreamForEpoch(item *GuildQueueItem, epoch uint64) {
	if item == nil || p.playbackRecovering.Load() || p.playbackEpoch.Load() != epoch {
		return
	}
	ctx, cancel := p.contextForPlaybackEpoch(item.Context)
	defer cancel()
	stream, err := resolveStreamWhileQueued(ctx, func() bool {
		return !p.playbackRecovering.Load() && p.playbackEpoch.Load() == epoch && p.getIndexForItem(item) >= 0
	}, func(ctx context.Context) (*youtube.YoutubeStream, error) {
		return p.getVideoStream(ctx, item.Video)
	})
	p.playbackEventsMu.Lock()
	if ctx.Err() != nil || p.playbackRecovering.Load() || p.playbackEpoch.Load() != epoch || p.getIndexForItem(item) < 0 {
		p.playbackEventsMu.Unlock()
		return
	}
	if err == nil {
		item.Stream = stream
	}
	p.playbackEventsMu.Unlock()
	p.launchLoadRetryTask(func() { p.playNextForEpoch(epoch) })
}

func (p *GuildPlayer) resolveCurrentQueuedByForEpoch(item *GuildQueueItem, epoch uint64) {
	queuedBy := p.resolveQueuedBy(item)
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	if p.playbackRecovering.Load() || p.playbackEpoch.Load() != epoch {
		return
	}
	p.currentItemMutex.RLock()
	currentItem := p.CurrentItem
	p.currentItemMutex.RUnlock()
	current := p.playbackState.Current()
	if currentItem == item && current != nil && current.VideoID == item.Video.VideoID {
		current.QueuedBy = queuedBy
		p.playbackState.SetCurrent(*current)
	}
}
