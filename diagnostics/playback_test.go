package diagnostics

import (
	"testing"
	"time"
)

func TestPlaybackDiagnosticsCollector(t *testing.T) {
	dc := NewDiagnosticsCollector(5)

	d1 := PlaybackDiagnostics{
		Timestamp:     time.Now(),
		GuildID:       123,
		IsPlaying:     true,
		IsPaused:      false,
		CurrentVideo:  "abc123",
		CurrentTitle:  "Test Song",
		QueueLength:   3,
		PlaybackEpoch: 1,
	}
	dc.RecordPlayback(d1)

	d2 := PlaybackDiagnostics{
		Timestamp:     time.Now().Add(1 * time.Second),
		GuildID:       123,
		IsPlaying:     false,
		IsPaused:      true,
		CurrentVideo:  "abc123",
		CurrentTitle:  "Test Song",
		QueueLength:   2,
		PlaybackEpoch: 1,
	}
	dc.RecordPlayback(d2)

	history := dc.PlaybackHistory()
	if len(history) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(history))
	}
	if history[0].IsPlaying != true {
		t.Errorf("first entry should have IsPlaying=true")
	}
	if history[1].IsPlaying != false {
		t.Errorf("second entry should have IsPlaying=false")
	}
}

func TestReconnectDiagnosticsCollector(t *testing.T) {
	dc := NewDiagnosticsCollector(5)

	r1 := ReconnectDiagnostics{
		Timestamp:           time.Now(),
		GuildID:             456,
		VoiceConnected:      true,
		VoiceRecoveryEnabled: true,
		RecoveryActive:      true,
		Recovering:          false,
		ReconnectAttempts:   1,
		MaxReconnectAttempts: 5,
		AttemptsExhausted:   false,
		LifecycleGeneration: 10,
	}
	dc.RecordReconnect(r1)

	r2 := ReconnectDiagnostics{
		Timestamp:           time.Now().Add(100 * time.Millisecond),
		GuildID:             456,
		VoiceConnected:      true,
		VoiceRecoveryEnabled: true,
		RecoveryActive:      false,
		Recovering:          false,
		ReconnectAttempts:   1,
		MaxReconnectAttempts: 5,
		AttemptsExhausted:   false,
		LifecycleGeneration: 10,
	}
	dc.RecordReconnect(r2)

	history := dc.ReconnectHistory()
	if len(history) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(history))
	}
	if history[0].RecoveryActive != true {
		t.Errorf("first entry should have RecoveryActive=true")
	}
	if history[1].RecoveryActive != false {
		t.Errorf("second entry should have RecoveryActive=false")
	}
}

func TestBoundedHistory(t *testing.T) {
	dc := NewDiagnosticsCollector(3)

	for i := 0; i < 5; i++ {
		d := PlaybackDiagnostics{
			Timestamp:    time.Now(),
			GuildID:      uint64(i),
			IsPlaying:    true,
			QueueLength:  i,
			PlaybackEpoch: uint64(i),
		}
		dc.RecordPlayback(d)
	}

	history := dc.PlaybackHistory()
	if len(history) != 3 {
		t.Fatalf("expected max 3 entries, got %d", len(history))
	}
	// Oldest entries should be dropped; we should see indices 2, 3, 4
	if history[0].GuildID != 2 || history[1].GuildID != 3 || history[2].GuildID != 4 {
		t.Errorf("history should contain only the most recent 3 entries")
	}
}

func TestStreamResolutionMetrics(t *testing.T) {
	dc := NewDiagnosticsCollector(10)

	m1 := &StreamResolutionMetrics{
		Timestamp:         time.Now(),
		GuildID:           789,
		TotalAttempts:     10,
		SuccessCount:      7,
		TimeoutCount:      2,
		BusyRetries:       1,
		OtherFailures:     0,
		LastAttemptTime:   time.Now(),
		LastAttemptOK:     true,
		LastFailureClass:  "",
	}
	dc.RecordStreamResolution(m1)

	m := dc.StreamMetrics(789)
	if m == nil {
		t.Fatalf("expected metrics for guild 789")
	}
	if m.SuccessCount != 7 {
		t.Errorf("expected SuccessCount=7, got %d", m.SuccessCount)
	}

	// Verify immutability of returned copy
	m.SuccessCount = 999
	m2 := dc.StreamMetrics(789)
	if m2.SuccessCount != 7 {
		t.Errorf("metrics should be immutable; returned copy was modified in underlying store")
	}
}

func TestAllStreamMetrics(t *testing.T) {
	dc := NewDiagnosticsCollector(10)

	m1 := &StreamResolutionMetrics{GuildID: 100, SuccessCount: 5}
	m2 := &StreamResolutionMetrics{GuildID: 200, SuccessCount: 10}
	dc.RecordStreamResolution(m1)
	dc.RecordStreamResolution(m2)

	all := dc.AllStreamMetrics()
	if len(all) != 2 {
		t.Fatalf("expected 2 metrics, got %d", len(all))
	}
	if all[100].SuccessCount != 5 {
		t.Errorf("metrics for guild 100 should have SuccessCount=5")
	}
	if all[200].SuccessCount != 10 {
		t.Errorf("metrics for guild 200 should have SuccessCount=10")
	}
}

func TestClearHistory(t *testing.T) {
	dc := NewDiagnosticsCollector(10)

	d := PlaybackDiagnostics{
		Timestamp:    time.Now(),
		GuildID:      1,
		IsPlaying:    true,
		PlaybackEpoch: 1,
	}
	dc.RecordPlayback(d)

	r := ReconnectDiagnostics{
		Timestamp: time.Now(),
		GuildID:   1,
	}
	dc.RecordReconnect(r)

	m := &StreamResolutionMetrics{GuildID: 1}
	dc.RecordStreamResolution(m)

	if len(dc.PlaybackHistory()) != 1 || len(dc.ReconnectHistory()) != 1 || len(dc.AllStreamMetrics()) != 1 {
		t.Fatalf("expected data before clear")
	}

	dc.ClearHistory()

	if len(dc.PlaybackHistory()) != 0 || len(dc.ReconnectHistory()) != 0 || len(dc.AllStreamMetrics()) != 0 {
		t.Errorf("expected empty history after clear")
	}
}

func TestDefaultCollector(t *testing.T) {
	// Global Collector should be initialized
	if Collector == nil {
		t.Fatalf("global Collector should be initialized")
	}
	// Collector is initialized once at package init time, so just verify it exists
	// and has the expected structure (maxHistorySize is set during init)
	if Collector.maxHistorySize == 0 {
		t.Errorf("global Collector should have maxHistorySize set")
	}
}
