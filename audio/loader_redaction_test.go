package audio

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
)

const ffmpegSignedSecret = "https://signed.example.test/audio?token=VERY_SECRET_TOKEN"

func installRedactionFakeFFmpeg(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	binary := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := os.Getenv("PATH")
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+oldPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Setenv("PATH", oldPath) })
}

func captureLoaderLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	logger := log.StandardLogger()
	old := logger.Out
	buffer := &bytes.Buffer{}
	logger.SetOutput(buffer)
	t.Cleanup(func() { logger.SetOutput(old) })
	return buffer
}

func waitForTerminalNotification(t *testing.T, loader *Loader, timeout time.Duration) PlaybackNotification {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case event := <-loader.Notifications:
			if event.Event == PlaybackLoadError || event.Event == PlaybackLoaded {
				return event
			}
		case <-timer.C:
			t.Fatal("timed out waiting for terminal loader notification")
		}
	}
}

func TestLoaderRedactsSignedFFmpegStderrFor403AndOtherErrors(t *testing.T) {
	for _, tc := range []struct {
		name, stderr, wantClass string
	}{
		{name: "403 preserved", stderr: "Server returned 403 Forbidden for " + ffmpegSignedSecret, wantClass: "403 Forbidden"},
		{name: "non-403 redacted", stderr: "decoder failed for " + ffmpegSignedSecret, wantClass: "ffmpeg exited with error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installRedactionFakeFFmpeg(t, "echo '"+tc.stderr+"' >&2\nexit 1\n")
			logs := captureLoaderLogs(t)
			loader := NewLoader()
			loader.Load(context.Background(), LoadJob{URL: "https://source.example/input", VideoID: "test-video", Title: "test"})
			event := waitForTerminalNotification(t, loader, 5*time.Second)
			if event.Event != PlaybackLoadError {
				t.Fatalf("event = %s, want load error", event.Event)
			}
			if event.Error == nil || *event.Error == nil {
				t.Fatal("load error notification has no error")
			}
			message := (*event.Error).Error()
			if strings.Contains(message, "signed.example.test") || strings.Contains(message, "VERY_SECRET_TOKEN") {
				t.Fatalf("emitted error leaked signed URL: %q", message)
			}
			if strings.Contains(logs.String(), "signed.example.test") || strings.Contains(logs.String(), "VERY_SECRET_TOKEN") {
				t.Fatalf("loader log leaked signed URL: %s", logs.String())
			}
			if !strings.Contains(message, tc.wantClass) {
				t.Fatalf("emitted error = %q, want classification %q", message, tc.wantClass)
			}
			if tc.name == "403 preserved" && !strings.Contains(logs.String(), "403 Forbidden") {
				t.Fatalf("safe log did not preserve 403 classification: %s", logs.String())
			}
		})
	}
}

func TestLoaderWaitDelayBoundsInheritedStderrAndKeepsSafe403Class(t *testing.T) {
	installRedactionFakeFFmpeg(t, "echo '403 Forbidden for "+ffmpegSignedSecret+"' >&2\nhead -c 3840 /dev/zero\n(sleep 5 >/dev/null) &\nexit 1\n")
	logs := captureLoaderLogs(t)
	loader := NewLoader()
	started := time.Now()
	loader.Load(context.Background(), LoadJob{URL: "https://source.example/input", VideoID: "wait-delay-video", Title: "test"})
	event := waitForTerminalNotification(t, loader, 4*time.Second)
	elapsed := time.Since(started)
	if event.Event != PlaybackLoadError {
		t.Fatalf("event = %s, want load error", event.Event)
	}
	if event.Error == nil || *event.Error == nil {
		t.Fatal("load error notification has no error")
	}
	message := (*event.Error).Error()
	if !strings.Contains(message, "403 Forbidden") {
		t.Fatalf("wait-delay error lost 403 classification: %q", message)
	}
	if strings.Contains(message, "signed.example.test") || strings.Contains(message, "VERY_SECRET_TOKEN") {
		t.Fatalf("wait-delay error leaked signed URL: %q", message)
	}
	if strings.Contains(logs.String(), "signed.example.test") || strings.Contains(logs.String(), "VERY_SECRET_TOKEN") {
		t.Fatalf("wait-delay log leaked signed URL: %s", logs.String())
	}
	if elapsed > 3*time.Second {
		t.Fatalf("WaitDelay took %s, want bounded completion under 3s", elapsed)
	}
}
