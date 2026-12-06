// Package diagnostics provides integration helpers for recording durable incident events and controller state snapshots.
package diagnostics

import (
	"context"
	"errors"
	"time"
)

// CapturePlaybackSnapshot creates a PlaybackDiagnostics snapshot from controller state.
// All parameters are safe metadata only; this function never accesses production services or secrets.
//
// Parameters:
//   - guildID: numeric guild identifier
//   - isPlaying, isPaused: boolean playback state flags
//   - currentVideoID, currentTitle: safe metadata about current track
//   - queueLength: count of items in queue
//   - playbackEpoch: epoch identifier for correlation
//
// Returns a frozen snapshot suitable for storage in the diagnostics collector.
func CapturePlaybackSnapshot(guildID uint64, isPlaying, isPaused bool, currentVideoID, currentTitle string, queueLength int, playbackEpoch uint64) PlaybackDiagnostics {
	return PlaybackDiagnostics{
		Timestamp:     time.Now().UTC(),
		GuildID:       guildID,
		IsPlaying:     isPlaying,
		IsPaused:      isPaused,
		CurrentVideo:  currentVideoID,
		CurrentTitle:  currentTitle,
		QueueLength:   queueLength,
		PlaybackEpoch: playbackEpoch,
	}
}

// CaptureReconnectSnapshot creates a ReconnectDiagnostics snapshot from voice recovery state.
// All parameters are safe booleans and attempt counters; never includes URLs, secrets, or connection details.
//
// Parameters:
//   - guildID: numeric guild identifier
//   - voi connected, recoveryEnabled, recoveryActive, recovering: boolean state flags
//   - attemptCount, maxAttempts: counters for reconnection attempts
//   - lifecycleGeneration: generation number for correlation
//
// Returns a frozen snapshot suitable for storage in the diagnostics collector.
func CaptureReconnectSnapshot(guildID uint64, voiceConnected, recoveryEnabled, recoveryActive, recovering bool, attemptCount, maxAttempts int, lifecycleGeneration uint64) ReconnectDiagnostics {
	return ReconnectDiagnostics{
		Timestamp:            time.Now().UTC(),
		GuildID:              guildID,
		VoiceConnected:       voiceConnected,
		VoiceRecoveryEnabled: recoveryEnabled,
		RecoveryActive:       recoveryActive,
		Recovering:           recovering,
		ReconnectAttempts:    attemptCount,
		MaxReconnectAttempts: maxAttempts,
		AttemptsExhausted:    attemptCount >= maxAttempts && maxAttempts > 0,
		LifecycleGeneration:  lifecycleGeneration,
	}
}

// RecordStreamResolutionAttempt updates stream resolution metrics with an attempt outcome.
// failureClass may be one of: "timeout", "busy", "other", or "" (success).
func RecordStreamResolutionAttempt(guildID uint64, succeeded bool, failureClass string) {
	Collector.mu.Lock()
	defer Collector.mu.Unlock()

	m, exists := Collector.resolutionMetrics[guildID]
	if !exists {
		m = &StreamResolutionMetrics{
			GuildID: guildID,
		}
		Collector.resolutionMetrics[guildID] = m
	}

	m.Timestamp = time.Now().UTC()
	m.TotalAttempts++

	if succeeded {
		m.SuccessCount++
		m.LastAttemptOK = true
		m.LastFailureClass = ""
	} else {
		m.LastAttemptOK = false
		m.LastFailureClass = failureClass
		switch failureClass {
		case "timeout":
			m.TimeoutCount++
		case "busy":
			m.BusyRetries++
		case "other":
			m.OtherFailures++
		}
	}
	m.LastAttemptTime = time.Now().UTC()
}

// RecordStreamResolutionMetrics directly updates all metrics for a guild at once.
// Useful when capturing a full snapshot of current state.
func RecordStreamResolutionMetrics(guildID uint64, totalAttempts, successCount, timeoutCount, busyRetries, otherFailures int, lastOK bool, lastFailureClass string) {
	Collector.mu.Lock()
	defer Collector.mu.Unlock()

	m := &StreamResolutionMetrics{
		Timestamp:         time.Now().UTC(),
		GuildID:           guildID,
		TotalAttempts:     totalAttempts,
		SuccessCount:      successCount,
		TimeoutCount:      timeoutCount,
		BusyRetries:       busyRetries,
		OtherFailures:     otherFailures,
		LastAttemptTime:   time.Now().UTC(),
		LastAttemptOK:     lastOK,
		LastFailureClass:  lastFailureClass,
	}
	Collector.resolutionMetrics[guildID] = m
}

// RecordStreamResolutionOutcome records a stream resolution attempt to the durable incident journal.
// Safe to call from any goroutine; uses async buffered channel (capacity 64).
//
// Parameters:
//   - guildID: numeric guild identifier (safe metadata only)
//   - err: the error returned from stream resolution (may be nil for success)
//
// Categorizes errors into safe, non-secret failure classes:
//   - nil error → StreamResolutionOK (attempt counter = 1)
//   - ErrStreamBusy → StreamResolutionBusy (attempt counter = retry count, if tracked)
//   - context.DeadlineExceeded → StreamResolutionTimeout (attempt counter = 0)
//   - Any other error → StreamResolutionFailed (attempt counter = 0)
func RecordStreamResolutionOutcome(guildID uint64, err error) {
	if Default == nil {
		return
	}

	var event Event
	attempt := 0

	if err == nil {
		event = StreamResolutionOK
	} else if errors.Is(err, ErrStreamBusy) {
		event = StreamResolutionBusy
		// attempt is left as 0; if retries are tracked, can be set by caller
	} else if errors.Is(err, context.DeadlineExceeded) {
		event = StreamResolutionTimeout
	} else {
		event = StreamResolutionFailed
	}

	RecordAsync(event, attempt, guildID)
}

// ErrStreamBusy is a marker error type (defined in youtube/ package; imported here for reference).
// In actual use, controller will check errors.Is(err, youtube.ErrStreamBusy).
// This is a placeholder for type checking; the actual error comes from youtube/client.go.
var ErrStreamBusy error

// RecordFrameSendFailure records a frame send failure to the durable journal.
// Safe to call from playback loop goroutines; uses async buffered channel (capacity 64).
//
// Parameters:
//   - guildID: numeric guild identifier (safe metadata only)
//   - reason: safe categorization of which send path failed (from audio/player.go call sites):
//     "normal" (regular frames), "fade" (fade-out), "pause_drain" (pause wait),
//     "transition" (announcement/transition), "completion" (final drain)
//   - channelDepth: len(vc.OpusSend) if known and valid; pass 0 if unavailable
//   - channelCapacity: cap(vc.OpusSend) if known and valid; pass 0 if unavailable
//
// Never exposes URLs, secrets, or raw error details. Only reason category and safe numeric depth/capacity.
func RecordFrameSendFailure(guildID uint64, reason string, channelDepth, channelCapacity int) {
	if Default == nil {
		return
	}

	var event Event

	// Map reason strings to safe event types; unknown reasons default to "normal" category
	switch reason {
	case "normal":
		event = FrameSendFailureNormal
	case "fade":
		event = FrameSendFailureFade
	case "pause_drain":
		event = FrameSendFailurePauseDrain
	case "transition":
		event = FrameSendFailureTransition
	case "completion":
		event = FrameSendFailureCompletion
	default:
		event = FrameSendFailureNormal // safe fallback
	}

	// Use attempt field to encode safe numeric diagnostics:
	// attempt = (channelDepth << 8) | (min(channelCapacity, 255))
	// Allows up to 256 depth levels and 255 capacity levels without exposing raw values.
	// When both are 0 (unavailable), attempt stays 0.
	attempt := 0
	if channelDepth > 0 || channelCapacity > 0 {
		depth := channelDepth
		if depth > 255 {
			depth = 255 // cap at 8 bits
		}
		capacity := channelCapacity
		if capacity > 255 {
			capacity = 255
		}
		attempt = (depth << 8) | capacity
	}

	RecordAsync(event, attempt, guildID)
}
