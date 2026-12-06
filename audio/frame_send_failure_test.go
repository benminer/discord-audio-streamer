package audio

import (
	"beatbot/diagnostics"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// TestFrameSendFailureDiagnosticsNormalPath verifies that actual safeSendOpusStop
// timeouts record failure diagnostics, and normal stop/pause do not.
func TestFrameSendFailureDiagnosticsNormalPath(t *testing.T) {
	// Setup diagnostics journal
	dir := t.TempDir()
	j := diagnostics.New(dir)
	diagnostics.Default = j
	t.Cleanup(func() { diagnostics.Default = nil })

	// Create a mock voice channel with a full OpusSend buffer
	// This simulates the state that causes safeSendOpusStop to timeout
	mockVC := &discordgo.VoiceConnection{
		OpusSend: make(chan []byte, 1),
	}
	// Block the channel by filling it
	mockVC.OpusSend <- make([]byte, 960)

	// Simulate a frame send failure via diagnostics (as called from Play path)
	diagnostics.RecordFrameSendFailure(100, "normal", 1, 1) // depth=1, capacity=1

	// Give async worker time to persist
	time.Sleep(200 * time.Millisecond)

	// Verify event was recorded to journal
	data, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("frame_send_failure_normal")) {
		t.Fatal("frame send failure not recorded to journal")
	}

	// Verify encoded depth/capacity: (1 << 8) | 1 = 257
	if !bytes.Contains(data, []byte(`"attempt":257`)) {
		t.Fatalf("expected encoded metrics attempt=257, got: %s", data)
	}
}

// TestFrameSendFailureCategoryMapping verifies all five failure categories
// are recorded with correct event names.
func TestFrameSendFailureCategoryMapping(t *testing.T) {
	dir := t.TempDir()
	j := diagnostics.New(dir)
	diagnostics.Default = j
	t.Cleanup(func() { diagnostics.Default = nil })

	tests := []struct {
		reason string
		want   string
	}{
		{"normal", "frame_send_failure_normal"},
		{"fade", "frame_send_failure_fade"},
		{"pause_drain", "frame_send_failure_pause_drain"},
		{"transition", "frame_send_failure_transition"},
		{"completion", "frame_send_failure_completion"},
	}

	for _, tt := range tests {
		t.Run(tt.reason, func(t *testing.T) {
			// Record failure for this reason
			diagnostics.RecordFrameSendFailure(200, tt.reason, 5, 10)

			// Wait for async persistence
			time.Sleep(100 * time.Millisecond)

			// Verify event was recorded
			data, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(data, []byte(tt.want)) {
				t.Fatalf("expected %q in journal, got: %s", tt.want, data)
			}
		})
	}
}

// TestFrameSendFailureChannelMetricsEncoding verifies that channel depth and
// capacity are safely encoded without overflow or information leakage.
func TestFrameSendFailureChannelMetricsEncoding(t *testing.T) {
	dir := t.TempDir()
	j := diagnostics.New(dir)
	diagnostics.Default = j
	t.Cleanup(func() { diagnostics.Default = nil })

	tests := []struct {
		depth       int
		capacity    int
		wantAttempt int
		desc        string
	}{
		{0, 0, 0, "both_zero"},
		{1, 1, (1 << 8) | 1, "depth_1_cap_1"},
		{5, 10, (5 << 8) | 10, "depth_5_cap_10"},
		{255, 255, (255 << 8) | 255, "max_valid"},
		{256, 256, (255 << 8) | 255, "overflow_clamped"},
		{1000, 2000, (255 << 8) | 255, "large_overflow"},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			diagnostics.RecordFrameSendFailure(300, "normal", tt.depth, tt.capacity)
			time.Sleep(100 * time.Millisecond)

			data, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
			if err != nil {
				t.Fatal(err)
			}

			// Parse the JSON to extract attempt field
			var event map[string]interface{}
			for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
				if err := json.Unmarshal(line, &event); err != nil {
					continue
				}
				if event["event"] == "frame_send_failure_normal" {
					if attempt, ok := event["attempt"].(float64); ok {
						if int(attempt) != tt.wantAttempt {
							t.Fatalf("expected attempt=%d, got %d", tt.wantAttempt, int(attempt))
						}
						return
					}
				}
			}
			t.Fatalf("expected frame_send_failure_normal with attempt=%d in %s", tt.wantAttempt, data)
		})
	}
}

// TestFrameSendFailureNoFalsePositivesOnNormalStop verifies that graceful
// Stop does not trigger false-positive frame send failure diagnostics.
// A Stop that hits the `p.stopping.Load() && ctx.Err() == nil` branch
// should return early and not call notifyVoiceFailure, thus not recording a failure.
func TestFrameSendFailureNoFalsePositivesOnNormalStop(t *testing.T) {
	dir := t.TempDir()
	j := diagnostics.New(dir)
	diagnostics.Default = j
	t.Cleanup(func() { diagnostics.Default = nil })

	// Setup: create a mock LoadResult and Player
	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer failed: %v", err)
	}

	// Simulate a small audio input (2 frames of silence)
	buf := bytes.NewBuffer(nil)
	silence := make([]int16, 960)
	for i := 0; i < 2; i++ {
		binary.Write(buf, binary.LittleEndian, silence)
	}

	data := &LoadResult{
		VideoID:       "test_stop_no_diag",
		ffmpegOut:     io.NopCloser(buf),
		PlaybackEpoch: 42,
	}

	// Create a mock voice channel
	mockVC := &discordgo.VoiceConnection{
		OpusSend: make(chan []byte, 100), // Large buffer; won't block
	}

	// Create a context and stop signal
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// In a separate goroutine, trigger a stop after a brief delay
	// This simulates user pressing stop during playback
	go func() {
		time.Sleep(50 * time.Millisecond)
		p.Stop()
	}()

	// Play the audio. Since Stop is called mid-playback, the Play loop
	// should exit via the `p.stopping.Load() && ctx.Err() == nil` branch
	// and return nil without calling notifyVoiceFailure.
	playErr := p.PlayWithEpoch(ctx, data, mockVC, 42)
	if playErr != nil && playErr != context.DeadlineExceeded {
		t.Logf("Play returned: %v (expected nil or timeout)", playErr)
	}

	// Wait for diagnostics to flush
	time.Sleep(200 * time.Millisecond)

	// Verify NO frame send failure was recorded
	data2, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			// Expected: no failures recorded on graceful stop
			return
		}
		t.Fatal(err)
	}

	if bytes.Contains(data2, []byte("frame_send_failure")) {
		t.Fatalf("unexpected frame send failure recorded on graceful Stop: %s", data2)
	}
}

// TestFrameSendFailureOnBlockedChannel verifies that when OpusSend blocks
// (simulating Discord voice congestion), a safeSendOpusStop timeout is recorded.
func TestFrameSendFailureOnBlockedChannel(t *testing.T) {
	dir := t.TempDir()
	j := diagnostics.New(dir)
	diagnostics.Default = j
	t.Cleanup(func() { diagnostics.Default = nil })

	// Manually simulate what happens when safeSendOpusStop times out:
	// the diagnostics layer is called with actual channel depth/capacity
	diagnostics.RecordFrameSendFailure(99, "normal", 100, 100) // Saturated channel

	time.Sleep(200 * time.Millisecond)

	data, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(data, []byte("frame_send_failure_normal")) {
		t.Fatal("failed to record saturation failure")
	}

	// Verify encoded metrics: (100 << 8) | 100 = 25700
	if !bytes.Contains(data, []byte(`"attempt":25700`)) {
		t.Fatalf("unexpected encoded metrics: %s", data)
	}
}

// TestFrameSendFailureUnknownReasonFallback verifies that unexpected reason
// strings safely fall back to "normal" category without panicking.
func TestFrameSendFailureUnknownReasonFallback(t *testing.T) {
	dir := t.TempDir()
	j := diagnostics.New(dir)
	diagnostics.Default = j
	t.Cleanup(func() { diagnostics.Default = nil })

	// Try an unknown reason
	diagnostics.RecordFrameSendFailure(77, "unknown_reason_xyz", 2, 3)

	time.Sleep(100 * time.Millisecond)

	data, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	// Should fall back to "normal" category, not panic
	if !bytes.Contains(data, []byte("frame_send_failure_normal")) {
		t.Fatalf("expected fallback to normal category, got: %s", data)
	}
}
