package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sentry "github.com/getsentry/sentry-go"
	log "github.com/sirupsen/logrus"
)

const redactionTestSecret = "SYNTHETIC_SIGNED_TOKEN_7d1c9f"

const redactionFakeYtDlp = `#!/bin/sh
url=""
for arg in "$@"; do url="$arg"; done
id="${url##*=}"
printf '%s\n' "$id" >> "$ATTEMPTS_FILE"
case "$id" in
  age-case)
    echo "ERROR: Sign in to confirm your age https://cdn.example/audio?token=SYNTHETIC_SIGNED_TOKEN_7d1c9f&key=API_KEY_SECRET" >&2
    exit 1
    ;;
  private-case)
    echo "ERROR: Private video https://cdn.example/audio?token=SYNTHETIC_SIGNED_TOKEN_7d1c9f&key=API_KEY_SECRET" >&2
    exit 1
    ;;
  generic-case)
    echo "ERROR: upstream exploded https://cdn.example/audio?token=SYNTHETIC_SIGNED_TOKEN_7d1c9f&key=API_KEY_SECRET" >&2
    exit 1
    ;;
  success-case)
    echo "https://cdn.example/audio/success?signature=EXPECTED_SUCCESS_URL"
    exit 0
    ;;
esac
`

type recordingSentryTransport struct {
	mu     sync.Mutex
	events []*sentry.Event
}

func (t *recordingSentryTransport) Configure(sentry.ClientOptions)        {}
func (t *recordingSentryTransport) Flush(time.Duration) bool              { return true }
func (t *recordingSentryTransport) FlushWithContext(context.Context) bool { return true }
func (t *recordingSentryTransport) Close()                                {}
func (t *recordingSentryTransport) SendEvent(event *sentry.Event) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.events = append(t.events, event)
}
func (t *recordingSentryTransport) snapshot() []*sentry.Event {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]*sentry.Event(nil), t.events...)
}

func installRedactionFakeYtDlp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "yt-dlp"), []byte(redactionFakeYtDlp), 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := os.Getenv("PATH")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+oldPath)
	attempts := filepath.Join(dir, "attempts")
	t.Setenv("ATTEMPTS_FILE", attempts)
	return attempts
}

func installRecordingSentry(t *testing.T) *recordingSentryTransport {
	t.Helper()
	hub := sentry.CurrentHub()
	previousClient := hub.Client()
	transport := &recordingSentryTransport{}
	if err := sentry.Init(sentry.ClientOptions{
		Dsn:       "https://public@example.invalid/1",
		Transport: transport,
	}); err != nil {
		t.Fatalf("initialize test Sentry client: %v", err)
	}
	t.Cleanup(func() {
		sentry.Flush(time.Second)
		hub.BindClient(previousClient)
	})
	return transport
}

func captureYtDlpLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	logger := log.StandardLogger()
	oldOut, oldLevel := logger.Out, logger.Level
	buffer := new(bytes.Buffer)
	logger.SetOutput(buffer)
	logger.SetLevel(log.TraceLevel)
	t.Cleanup(func() {
		logger.SetOutput(oldOut)
		logger.SetLevel(oldLevel)
	})
	return buffer
}

func assertNoSyntheticSecrets(t *testing.T, value string) {
	t.Helper()
	for _, secret := range []string{redactionTestSecret, "API_KEY_SECRET", "cdn.example/audio?"} {
		if strings.Contains(value, secret) {
			t.Fatalf("sensitive yt-dlp content leaked (%q) in %q", secret, value)
		}
	}
}

func attemptCount(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		t.Fatal(err)
	}
	return len(bytes.Fields(data))
}

func TestGetVideoStreamRedactsYtDlpFailureFromLogsReturnAndSentry(t *testing.T) {
	installRedactionFakeYtDlp(t)
	cases := []struct {
		name string
		id   string
		want string
		age  bool
	}{
		{name: "age restricted sentinel", id: "age-case", want: "age restricted", age: true},
		{name: "allowlisted private video", id: "private-case", want: "private video"},
		{name: "unknown output fallback", id: "generic-case", want: "video unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := installRecordingSentry(t)
			logs := captureYtDlpLogs(t)
			attempts := filepath.Join(t.TempDir(), "attempts")
			t.Setenv("ATTEMPTS_FILE", attempts)
			stream, err := GetVideoStream(context.Background(), VideoResponse{VideoID: tc.id})
			if stream != nil {
				t.Fatalf("GetVideoStream returned stream after extraction failure: %#v", stream)
			}
			if tc.age {
				if !errors.Is(err, ErrAgeRestricted) {
					t.Fatalf("error = %v, want ErrAgeRestricted", err)
				}
				if got := len(transport.snapshot()); got != 0 {
					t.Fatalf("age restriction emitted %d Sentry events, want none", got)
				}
			} else {
				if err == nil || err.Error() != tc.want {
					t.Fatalf("error = %v, want fixed category %q", err, tc.want)
				}
				events := transport.snapshot()
				if len(events) != 1 {
					t.Fatalf("got %d Sentry events, want 1", len(events))
				}
				if len(events[0].Exception) == 0 {
					t.Fatal("Sentry event has no exception")
				}
				foundCategory := false
				for _, exception := range events[0].Exception {
					assertNoSyntheticSecrets(t, exception.Value)
					if strings.Contains(exception.Value, tc.want) {
						foundCategory = true
					}
				}
				if !foundCategory {
					t.Fatalf("Sentry exceptions %#v do not contain safe category %q", events[0].Exception, tc.want)
				}
				encoded, marshalErr := json.Marshal(events[0])
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				assertNoSyntheticSecrets(t, string(encoded))
			}
			if got := attemptCount(t, attempts); got != 3 {
				t.Fatalf("yt-dlp attempts = %d, want 3", got)
			}
			assertNoSyntheticSecrets(t, err.Error())
			assertNoSyntheticSecrets(t, logs.String())
		})
	}
}

func TestGetVideoStreamRedactionPreservesSuccessfulStreamURL(t *testing.T) {
	attempts := installRedactionFakeYtDlp(t)
	logs := captureYtDlpLogs(t)
	stream, err := GetVideoStream(context.Background(), VideoResponse{VideoID: "success-case", Title: "ok"})
	if err != nil {
		t.Fatalf("GetVideoStream: %v", err)
	}
	want := "https://cdn.example/audio/success?signature=EXPECTED_SUCCESS_URL"
	if stream == nil || stream.StreamURL != want {
		t.Fatalf("stream URL = %#v, want %q", stream, want)
	}
	if got := attemptCount(t, attempts); got != 1 {
		t.Fatalf("yt-dlp attempts = %d, want 1", got)
	}
	if strings.Contains(logs.String(), redactionTestSecret) {
		t.Fatalf("unexpected synthetic secret in logs: %s", fmt.Sprint(logs.String()))
	}
}
