package audio

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
)

const ffmpegSignedSecret = "https://signed.example.test/audio?token=VERY_SECRET_TOKEN"

func installRedactionFakeFFmpeg(t *testing.T, script string) string {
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
	return dir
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
	childPIDPath := filepath.Join(t.TempDir(), "wait-delay-child.pid")
	installRedactionFakeFFmpeg(t, "echo '403 Forbidden for "+ffmpegSignedSecret+"' >&2\nhead -c 3840 /dev/zero\nsleep 5 >/dev/null &\necho $! > "+shellQuote(childPIDPath)+"\nexit 1\n")
	stopFakeChildOnCleanup(t, childPIDPath)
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

func TestLoaderNormalSuccessEmitsLoadedAudio(t *testing.T) {
	installRedactionFakeFFmpeg(t, "head -c 192000 /dev/zero\n") // one second of PCM
	loader := NewLoader()
	loader.Load(context.Background(), LoadJob{URL: "fake://input", VideoID: "success-video", Title: "success"})
	event := waitForTerminalNotification(t, loader, 5*time.Second)
	if event.Event != PlaybackLoaded {
		t.Fatalf("event = %s, want PlaybackLoaded (error: %v)", event.Event, event.Error)
	}
	if event.LoadResult == nil {
		t.Fatal("successful load has no LoadResult")
	}
	if event.LoadResult.Duration != time.Second {
		t.Fatalf("duration = %s, want 1s", event.LoadResult.Duration)
	}
}

func TestLoaderErrWaitDelayOnSuccessfulProcessStillEmitsLoaded(t *testing.T) {
	childPIDPath := filepath.Join(t.TempDir(), "wait-delay-child.pid")
	installRedactionFakeFFmpeg(t, "head -c 192000 /dev/zero\nsleep 5 >/dev/null &\necho $! > "+shellQuote(childPIDPath)+"\nexit 0\n")
	stopFakeChildOnCleanup(t, childPIDPath)
	logs := captureLoaderLogs(t)
	loader := NewLoader()
	started := time.Now()
	loader.Load(context.Background(), LoadJob{URL: "fake://input", VideoID: "wait-delay-success", Title: "success"})
	event := waitForTerminalNotification(t, loader, 4*time.Second)
	elapsed := time.Since(started)
	if event.Event != PlaybackLoaded {
		t.Fatalf("event = %s, want PlaybackLoaded after WaitDelay (error: %v)", event.Event, event.Error)
	}
	if event.LoadResult == nil || event.LoadResult.Duration != time.Second {
		t.Fatalf("successful wait-delay load result = %+v, want 1s audio", event.LoadResult)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("WaitDelay took %s, want bounded completion under 3s", elapsed)
	}
	if strings.Contains(logs.String(), "ERROR: unexpected") {
		t.Fatalf("unexpected loader log: %s", logs.String())
	}
}

func TestLoaderTimeoutKillsProcessAndRedactsStderr(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "ffmpeg.pid")
	startedPath := filepath.Join(dir, "ffmpeg.started")
	stderr := "403 Forbidden for " + ffmpegSignedSecret
	script := "echo '" + stderr + "' >&2\necho $$ > " + shellQuote(pidPath) + "\ntouch " + shellQuote(startedPath) + "\nexec sleep 60\n"
	installRedactionFakeFFmpeg(t, script)
	logs := captureLoaderLogs(t)
	loader := NewLoader()
	loader.loadTimeoutOverride = 150 * time.Millisecond
	loadDone := make(chan struct{})
	go func() {
		loader.Load(context.Background(), LoadJob{URL: "fake://input", VideoID: "timeout-video", Title: "timeout"})
		close(loadDone)
	}()

	deadline := time.After(3 * time.Second)
	for {
		if _, err := os.Stat(startedPath); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("fake FFmpeg process did not start")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	pidBytes, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("invalid fake FFmpeg pid %q: %v", pidBytes, err)
	}

	select {
	case <-loadDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Loader did not return after timeout killed FFmpeg")
	}
	event := waitForTerminalNotification(t, loader, time.Second)
	if event.Event != PlaybackLoadError {
		t.Fatalf("event = %s, want PlaybackLoadError", event.Event)
	}
	if event.Error == nil || *event.Error == nil {
		t.Fatal("timeout notification missing error")
	}
	message := (*event.Error).Error()
	if !strings.Contains(message, "ffmpeg timed out after") || !strings.Contains(message, "403 Forbidden") {
		t.Fatalf("timeout error did not preserve timeout/403 classification: %q", message)
	}
	if strings.Contains(message, "signed.example.test") || strings.Contains(message, "VERY_SECRET_TOKEN") {
		t.Fatalf("timeout error leaked signed URL: %q", message)
	}
	if strings.Contains(logs.String(), "signed.example.test") || strings.Contains(logs.String(), "VERY_SECRET_TOKEN") {
		t.Fatalf("timeout log leaked signed URL: %s", logs.String())
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("fake FFmpeg pid %d still exists after timeout kill (signal result %v)", pid, err)
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func stopFakeChildOnCleanup(t *testing.T, pidPath string) {
	t.Helper()
	t.Cleanup(func() {
		pidBytes, err := os.ReadFile(pidPath)
		if err != nil {
			return
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
		if err != nil {
			return
		}
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}
