package diagnostics

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestJournalRejectsUnapprovedFieldsAndRotates(t *testing.T) {
	dir := t.TempDir()
	j := New(dir)
	if err := j.Record(Event("https://example.invalid/?token=secret"), 1); err == nil {
		t.Fatal("accepted unknown event")
	}
	path := filepath.Join(dir, "incident-events.jsonl")
	full := bytes.Repeat([]byte("{}\n"), int(maxFileBytes/3))
	if err := os.WriteFile(path, full, 0600); err != nil {
		t.Fatal(err)
	}
	if err := j.Record(RecoveryAttempt, 2); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var event map[string]interface{}
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatal(err)
	}
	if event["event"] != string(RecoveryAttempt) || event["attempt"] != float64(2) {
		t.Fatalf("unexpected event: %v", event)
	}
	if info, err := os.Stat(path + ".1"); err != nil || info.Size() != int64(len(full)) {
		t.Fatalf("rotation failed: %v", err)
	}
}

func TestJournalSerializesConcurrentWrites(t *testing.T) {
	j := New(t.TempDir())
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := j.Record(RecoverySucceeded, 1); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	data, err := os.ReadFile(j.path)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var v map[string]interface{}
		if err := json.Unmarshal(line, &v); err != nil {
			t.Fatal(err)
		}
		count++
	}
	if count != 20 {
		t.Fatalf("got %d events", count)
	}
}

func TestJournalRepairsPartialFinalRecord(t *testing.T) {
	j := New(t.TempDir())
	if err := os.WriteFile(j.path, []byte("{\"event\":\"old\"}\n{\"partial\":"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := j.Record(RecoveryFailed, 0); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(j.path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("got %d lines", len(lines))
	}
	for _, line := range lines {
		if !json.Valid(line) {
			t.Fatalf("invalid journal record: %q", line)
		}
	}
}

func TestJournalRepairsPartialBeforeRotation(t *testing.T) {
	j := New(t.TempDir())
	full := bytes.Repeat([]byte("{}\n"), int(maxFileBytes/3)-1)
	full = append(full, []byte("{\"unfinished\":")...)
	if err := os.WriteFile(j.path, full, 0600); err != nil {
		t.Fatal(err)
	}
	if err := j.Record(RecoverySucceeded, 1); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(j.path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if !json.Valid(line) {
			t.Fatal("archive contains incomplete JSON")
		}
	}
}

func TestQueueOverflowDoesNotBlockCaller(t *testing.T) {
	old := Default
	t.Cleanup(func() { Default = old })
	j := &Journal{queue: make(chan entry, 1)}
	Default = j
	RecordAsync(RecoveryAttempt, 1, 42)
	done := make(chan struct{})
	go func() { RecordAsync(RecoveryAttempt, 2, 42); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("overflow blocked")
	}
	if j.dropped.Load() != 1 {
		t.Fatalf("dropped = %d", j.dropped.Load())
	}
}

func TestAsyncWorkerPersistsEvent(t *testing.T) {
	old := Default
	t.Cleanup(func() { Default = old })
	j := New(t.TempDir())
	Default = j
	RecordAsync(RecoveryAttempt, 2, 42)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(j.path)
		if err == nil && bytes.Contains(data, []byte(`"guild":42`)) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("worker did not persist event")
}

func TestAsyncWorkerReportsWriteFailure(t *testing.T) {
	old := Default
	t.Cleanup(func() { Default = old })
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	j := New(blocker)
	Default = j
	RecordAsync(RecoveryFailed, 0, 42)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if j.failed.Load() > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("worker did not report write failure")
}

func TestJournalStreamResolutionEvents(t *testing.T) {
	dir := t.TempDir()
	j := New(dir)

	// Record all stream resolution events
	events := []Event{StreamResolutionOK, StreamResolutionTimeout, StreamResolutionBusy, StreamResolutionFailed}
	for i, evt := range events {
		if err := j.Record(evt, i); err != nil {
			t.Fatalf("Record %s failed: %v", evt, err)
		}
	}

	// Verify all events were persisted
	data, err := os.ReadFile(j.path)
	if err != nil {
		t.Fatal(err)
	}

	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != len(events) {
		t.Fatalf("expected %d events, got %d", len(events), len(lines))
	}

	for i, line := range lines {
		var v map[string]interface{}
		if err := json.Unmarshal(line, &v); err != nil {
			t.Fatal(err)
		}
		if v["event"] != string(events[i]) {
			t.Errorf("event %d: expected %s, got %s", i, events[i], v["event"])
		}
		// attempt is omitted when 0, present otherwise
		if i > 0 && v["attempt"] != float64(i) {
			t.Errorf("event %d: expected attempt %d, got %v", i, i, v["attempt"])
		}
	}
}

func TestJournalFrameSendFailureEvents(t *testing.T) {
	dir := t.TempDir()
	j := New(dir)

	// Record all frame send failure event types
	events := []Event{
		FrameSendFailureNormal, FrameSendFailureFade, FrameSendFailurePauseDrain,
		FrameSendFailureTransition, FrameSendFailureCompletion,
	}
	for i, evt := range events {
		if err := j.Record(evt, i); err != nil {
			t.Fatalf("Record %s failed: %v", evt, err)
		}
	}

	// Verify all events were persisted
	data, err := os.ReadFile(j.path)
	if err != nil {
		t.Fatal(err)
	}

	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != len(events) {
		t.Fatalf("expected %d events, got %d", len(events), len(lines))
	}

	for i, line := range lines {
		var v map[string]interface{}
		if err := json.Unmarshal(line, &v); err != nil {
			t.Fatal(err)
		}
		if v["event"] != string(events[i]) {
			t.Errorf("event %d: expected %s, got %s", i, events[i], v["event"])
		}
	}
}
