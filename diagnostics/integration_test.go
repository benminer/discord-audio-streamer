package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRecordStreamResolutionOutcomeSuccess(t *testing.T) {
	dir := t.TempDir()
	j := New(dir)
	Default = j
	t.Cleanup(func() { Default = nil })

	RecordStreamResolutionOutcome(100, nil)
	time.Sleep(100 * time.Millisecond)

	data, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(data, []byte("stream_resolution_ok")) {
		t.Fatalf("expected stream_resolution_ok in journal, got: %s", data)
	}
}

func TestRecordStreamResolutionOutcomeTimeout(t *testing.T) {
	dir := t.TempDir()
	j := New(dir)
	Default = j
	t.Cleanup(func() { Default = nil })

	RecordStreamResolutionOutcome(200, context.DeadlineExceeded)
	time.Sleep(100 * time.Millisecond)

	data, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(data, []byte("stream_resolution_timeout")) {
		t.Fatalf("expected stream_resolution_timeout in journal, got: %s", data)
	}
}

func TestRecordStreamResolutionOutcomeGenericError(t *testing.T) {
	dir := t.TempDir()
	j := New(dir)
	Default = j
	t.Cleanup(func() { Default = nil })

	RecordStreamResolutionOutcome(300, context.Canceled)
	time.Sleep(100 * time.Millisecond)

	data, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(data, []byte("stream_resolution_failed")) {
		t.Fatalf("expected stream_resolution_failed in journal, got: %s", data)
	}
}

func TestRecordFrameSendFailureNormal(t *testing.T) {
	dir := t.TempDir()
	j := New(dir)
	Default = j
	t.Cleanup(func() { Default = nil })

	RecordFrameSendFailure(100, "normal", 5, 10)
	time.Sleep(100 * time.Millisecond)

	data, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(data, []byte("frame_send_failure:normal")) {
		t.Fatalf("expected frame_send_failure:normal in journal, got: %s", data)
	}

	// Verify encoded depth/capacity: (5 << 8) | 10 = 1290
	if !bytes.Contains(data, []byte(`"attempt":1290`)) {
		t.Fatalf("expected encoded attempt=1290, got: %s", data)
	}
}

func TestRecordFrameSendFailureAllCategories(t *testing.T) {
	dir := t.TempDir()
	j := New(dir)
	Default = j
	t.Cleanup(func() { Default = nil })

	tests := []struct {
		reason   string
		expected string
	}{
		{"normal", "frame_send_failure:normal"},
		{"fade", "frame_send_failure:fade"},
		{"pause_drain", "frame_send_failure:pause_drain"},
		{"transition", "frame_send_failure:transition"},
		{"completion", "frame_send_failure:completion"},
	}

	for i, tt := range tests {
		RecordFrameSendFailure(uint64(200+i), tt.reason, 1, 1)
		time.Sleep(50 * time.Millisecond)
	}

	time.Sleep(100 * time.Millisecond)

	data, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range tests {
		if !bytes.Contains(data, []byte(tt.expected)) {
			t.Fatalf("expected %q in journal, got: %s", tt.expected, data)
		}
	}
}

func TestRecordFrameSendFailureChannelMetricsEncoding(t *testing.T) {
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

	for i, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			// Each test gets its own temp dir to avoid file conflicts
			dir := t.TempDir()
			j := New(dir)
			old := Default
			Default = j
			t.Cleanup(func() { Default = old })

			RecordFrameSendFailure(uint64(300+i), "normal", tt.depth, tt.capacity)
			time.Sleep(150 * time.Millisecond)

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
				if event["event"] == "frame_send_failure:normal" {
					// When attempt=0, JSON omits it. Check for presence or value.
					attempt := 0.0
					if a, ok := event["attempt"]; ok {
						attempt = a.(float64)
					}
					if int(attempt) != tt.wantAttempt {
						t.Fatalf("expected attempt=%d, got %d", tt.wantAttempt, int(attempt))
					}
					return
				}
			}
			t.Fatalf("expected frame_send_failure:normal with attempt=%d in %s", tt.wantAttempt, data)
		})
	}
}

func TestRecordFrameSendFailureUnknownReasonFallback(t *testing.T) {
	dir := t.TempDir()
	j := New(dir)
	Default = j
	t.Cleanup(func() { Default = nil })

	// Try an unknown reason
	RecordFrameSendFailure(77, "unknown_reason_xyz", 2, 3)

	time.Sleep(100 * time.Millisecond)

	data, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	// Should fall back to "normal" category, not panic
	if !bytes.Contains(data, []byte("frame_send_failure:normal")) {
		t.Fatalf("expected fallback to normal category, got: %s", data)
	}
}
