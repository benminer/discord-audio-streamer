package audio

import (
	"beatbot/diagnostics"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func TestPlaybackFailureJournalUsesGuildNotEpoch(t *testing.T) {
	dir := t.TempDir()
	diagnostics.Default = diagnostics.New(dir)
	t.Cleanup(func() { diagnostics.Default = nil })
	p, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	const guild uint64 = 123456789012345678
	p.SetDiagnosticGuildID(guild)
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}
	vc.OpusSend <- []byte{1}
	data := &LoadResult{ffmpegOut: fakeInfiniteReader{}, VideoID: "test", Title: "test", Duration: time.Hour}
	if err := p.PlayWithEpoch(context.Background(), data, vc, 42); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "incident-events.jsonl")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil && len(b) > 0 {
			var record struct {
				Event   string `json:"event"`
				Guild   uint64 `json:"guild"`
				Attempt int    `json:"attempt"`
			}
			if err := json.Unmarshal(b, &record); err != nil {
				t.Fatal(err)
			}
			if record.Event != "frame_send_failure:normal" || record.Guild != guild || record.Attempt != 257 {
				t.Fatalf("unexpected record: %+v", record)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for persisted player failure")
}

func TestPlaybackCancellationDoesNotRecordFailure(t *testing.T) {
	for _, scenario := range []string{"cancel", "stop"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			diagnostics.Default = diagnostics.New(dir)
			t.Cleanup(func() { diagnostics.Default = nil })
			p, err := NewPlayer()
			if err != nil {
				t.Fatal(err)
			}
			p.SetDiagnosticGuildID(123)
			vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}
			vc.OpusSend <- []byte{1}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- p.PlayWithEpoch(ctx, &LoadResult{ffmpegOut: fakeInfiniteReader{}, VideoID: "test", Title: "test", Duration: time.Hour}, vc, 42)
			}()
			deadline := time.After(2 * time.Second)
			for {
				select {
				case n := <-p.Notifications:
					if n.Event == PlaybackStarted {
						goto started
					}
				case <-deadline:
					t.Fatal("playback did not start")
				}
			}
		started:
			if scenario == "cancel" {
				cancel()
			} else {
				p.Stop()
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("playback did not stop")
			}
			assertNoFailureBeforeBarrier(t, dir)
		})
	}
}

func TestTransitionCancellationDoesNotRecordFailure(t *testing.T) {
	dir := t.TempDir()
	diagnostics.Default = diagnostics.New(dir)
	t.Cleanup(func() { diagnostics.Default = nil })
	p, err := NewPlayer()
	if err != nil {
		t.Fatal(err)
	}
	p.SetDiagnosticGuildID(123)
	vc := &discordgo.VoiceConnection{OpusSend: make(chan []byte, 1)}
	vc.OpusSend <- []byte{1}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if p.playTransition(ctx, &TTSPlayback{Samples: make([]int16, 1920)}, vc, make(chan struct{}), 42) {
		t.Fatal("expected cancellation")
	}
	assertNoFailureBeforeBarrier(t, dir)
}

// The FIFO marker proves all records queued by the completed playback were written.
func assertNoFailureBeforeBarrier(t *testing.T, dir string) {
	t.Helper()
	diagnostics.RecordAsync(diagnostics.VoiceUnready, 0, 123)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(filepath.Join(dir, "incident-events.jsonl"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(`"event":"voice_unready"`)) {
			if bytes.Contains(b, []byte(`frame_send_failure`)) {
				t.Fatalf("unexpected failure journal: %s", b)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for journal barrier")
}
