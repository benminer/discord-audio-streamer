// Package diagnostics provides structured read-only diagnostics for playback and reconnect state.
package diagnostics

import (
	"sync"
	"time"
)

// PlaybackDiagnostics captures safe, structured snapshots of playback state.
// All fields are read-only after creation; never edited in place.
type PlaybackDiagnostics struct {
	Timestamp time.Time `json:"timestamp"`
	GuildID   uint64    `json:"guild_id"`

	// Current playback state (safe metadata only, no URLs or secrets)
	IsPlaying    bool   `json:"is_playing"`
	IsPaused     bool   `json:"is_paused"`
	CurrentVideo string `json:"current_video,omitempty"` // VideoID only
	CurrentTitle string `json:"current_title,omitempty"` // Safe, non-secret

	// Queue state (count only, no details)
	QueueLength int `json:"queue_length"`

	// Playback epoch for correlation (high-level only, no timing data)
	PlaybackEpoch uint64 `json:"playback_epoch"`
}

// ReconnectDiagnostics captures safe snapshots of voice recovery state.
type ReconnectDiagnostics struct {
	Timestamp time.Time `json:"timestamp"`
	GuildID   uint64    `json:"guild_id"`

	// Voice connection state (safe booleans only)
	VoiceConnected       bool   `json:"voice_connected"`
	VoiceRecoveryEnabled bool   `json:"voice_recovery_enabled"`
	RecoveryActive       bool   `json:"recovery_active"`
	Recovering           bool   `json:"recovering"`

	// Reconnect attempt tracking
	ReconnectAttempts     int `json:"reconnect_attempts"`
	MaxReconnectAttempts  int `json:"max_reconnect_attempts"`
	AttemptsExhausted     bool `json:"attempts_exhausted"`

	// Voice lifecycle generation for diagnostics correlation
	LifecycleGeneration uint64 `json:"lifecycle_generation"`
}

// StreamResolutionMetrics tracks stream loading success/failure patterns.
type StreamResolutionMetrics struct {
	Timestamp time.Time `json:"timestamp"`
	GuildID   uint64    `json:"guild_id"`

	// Resolution attempt counters (safe, non-secret)
	TotalAttempts  int `json:"total_attempts"`
	SuccessCount   int `json:"success_count"`
	TimeoutCount   int `json:"timeout_count"`
	BusyRetries    int `json:"busy_retries"`     // ErrStreamBusy retries
	OtherFailures  int `json:"other_failures"`   // Other errors (safe categorization only)

	// Last resolution attempt (time and safe categorization)
	LastAttemptTime  time.Time `json:"last_attempt_time,omitempty"`
	LastAttemptOK    bool      `json:"last_attempt_ok"`
	LastFailureClass string    `json:"last_failure_class,omitempty"` // "timeout" | "busy" | "other" | ""
}

// DiagnosticsCollector gathers playback and reconnect diagnostics from a GuildPlayer.
// Thread-safe; snapshots are immutable after creation.
type DiagnosticsCollector struct {
	mu sync.RWMutex

	// Bounded history (last N snapshots)
	playbackHistory   []PlaybackDiagnostics
	reconnectHistory  []ReconnectDiagnostics
	resolutionMetrics map[uint64]*StreamResolutionMetrics // by guild ID
	maxHistorySize    int
}

// NewDiagnosticsCollector creates a collector with bounded history.
func NewDiagnosticsCollector(maxHistory int) *DiagnosticsCollector {
	if maxHistory <= 0 {
		maxHistory = 100
	}
	return &DiagnosticsCollector{
		playbackHistory:   make([]PlaybackDiagnostics, 0, maxHistory),
		reconnectHistory:  make([]ReconnectDiagnostics, 0, maxHistory),
		resolutionMetrics: make(map[uint64]*StreamResolutionMetrics),
		maxHistorySize:    maxHistory,
	}
}

// RecordPlayback appends a playback snapshot; oldest is dropped if full.
func (dc *DiagnosticsCollector) RecordPlayback(d PlaybackDiagnostics) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	dc.playbackHistory = append(dc.playbackHistory, d)
	if len(dc.playbackHistory) > dc.maxHistorySize {
		dc.playbackHistory = dc.playbackHistory[1:]
	}
}

// RecordReconnect appends a reconnect snapshot; oldest is dropped if full.
func (dc *DiagnosticsCollector) RecordReconnect(d ReconnectDiagnostics) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	dc.reconnectHistory = append(dc.reconnectHistory, d)
	if len(dc.reconnectHistory) > dc.maxHistorySize {
		dc.reconnectHistory = dc.reconnectHistory[1:]
	}
}

// RecordStreamResolution updates or creates a stream resolution metrics entry for a guild.
func (dc *DiagnosticsCollector) RecordStreamResolution(m *StreamResolutionMetrics) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	dc.resolutionMetrics[m.GuildID] = m
}

// PlaybackHistory returns a snapshot of playback diagnostics history (read-only copy).
func (dc *DiagnosticsCollector) PlaybackHistory() []PlaybackDiagnostics {
	dc.mu.RLock()
	defer dc.mu.RUnlock()
	result := make([]PlaybackDiagnostics, len(dc.playbackHistory))
	copy(result, dc.playbackHistory)
	return result
}

// ReconnectHistory returns a snapshot of reconnect diagnostics history (read-only copy).
func (dc *DiagnosticsCollector) ReconnectHistory() []ReconnectDiagnostics {
	dc.mu.RLock()
	defer dc.mu.RUnlock()
	result := make([]ReconnectDiagnostics, len(dc.reconnectHistory))
	copy(result, dc.reconnectHistory)
	return result
}

// StreamMetrics returns stream resolution metrics for a guild (or nil if not tracked).
func (dc *DiagnosticsCollector) StreamMetrics(guildID uint64) *StreamResolutionMetrics {
	dc.mu.RLock()
	defer dc.mu.RUnlock()
	m := dc.resolutionMetrics[guildID]
	if m == nil {
		return nil
	}
	// Return a copy to prevent external mutation
	mCopy := *m
	return &mCopy
}

// AllStreamMetrics returns all stream resolution metrics (read-only copy).
func (dc *DiagnosticsCollector) AllStreamMetrics() map[uint64]*StreamResolutionMetrics {
	dc.mu.RLock()
	defer dc.mu.RUnlock()
	result := make(map[uint64]*StreamResolutionMetrics, len(dc.resolutionMetrics))
	for guildID, m := range dc.resolutionMetrics {
		mCopy := *m
		result[guildID] = &mCopy
	}
	return result
}

// ClearHistory clears all recorded diagnostics (useful for cleanup between test runs).
func (dc *DiagnosticsCollector) ClearHistory() {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	dc.playbackHistory = dc.playbackHistory[:0]
	dc.reconnectHistory = dc.reconnectHistory[:0]
	dc.resolutionMetrics = make(map[uint64]*StreamResolutionMetrics)
}

// Global collector instance (created once at startup).
var Collector *DiagnosticsCollector

func init() {
	Collector = NewDiagnosticsCollector(100)
}
