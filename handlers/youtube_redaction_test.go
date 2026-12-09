package handlers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"beatbot/config"
	"beatbot/controller"
	"beatbot/youtube"
)

type responseCaptureTransport struct {
	mu     sync.Mutex
	bodies []string
}

func (t *responseCaptureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	t.mu.Lock()
	t.bodies = append(t.bodies, string(body))
	t.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
}

func (t *responseCaptureTransport) snapshot() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.bodies...)
}

func installResponseCapture(t *testing.T) *responseCaptureTransport {
	t.Helper()
	capture := &responseCaptureTransport{}
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = capture
	t.Cleanup(func() { http.DefaultClient.Transport = old })
	return capture
}

func assertNoSignedURL(t *testing.T, bodies []string) {
	t.Helper()
	joined := strings.Join(bodies, "\n")
	if strings.Contains(joined, "signed.example.com") || strings.Contains(joined, "SECRETKEY123") {
		t.Fatalf("outgoing Discord response leaked upstream details: %s", joined)
	}
}

func TestDirectYouTubeLookupFailureSendsRedactedDiscordResponse(t *testing.T) {
	capture := installResponseCapture(t)
	manager := &Manager{AppID: "app", youtubeVideoLookup: func(context.Context, string) (youtube.VideoResponse, error) {
		return youtube.VideoResponse{}, errors.New("upstream error: https://signed.example.com/video?api_key=SECRETKEY123")
	}}
	interaction := &Interaction{Token: "token"}

	if _, ok := manager.fetchYouTubeVideoOrRespond(context.Background(), interaction, "video-id", true); ok {
		t.Fatal("lookup unexpectedly succeeded")
	}
	bodies := capture.snapshot()
	if len(bodies) != 1 {
		t.Fatalf("captured outgoing responses = %d, want 1", len(bodies))
	}
	assertNoSignedURL(t, bodies)
	if !strings.Contains(bodies[0], "Couldn't fetch that video's details") {
		t.Fatalf("outgoing Discord response = %s, want the generic video lookup message", bodies[0])
	}
}

func TestYouTubePlaylistFailureSendsRedactedDiscordResponse(t *testing.T) {
	config.NewConfig()
	capture := installResponseCapture(t)
	manager := &Manager{AppID: "app", youtubePlaylistLookup: func(context.Context, string, int) (*youtube.PlaylistResult, error) {
		return nil, errors.New("upstream error: https://signed.example.com/playlist?api_key=SECRETKEY123")
	}}
	interaction := &Interaction{Token: "token"}
	manager.handleYouTubePlaylist(context.Background(), interaction, &controller.GuildPlayer{}, "playlist-id")

	bodies := capture.snapshot()
	if len(bodies) != 2 {
		t.Fatalf("captured outgoing responses = %d, want initial acknowledgement and error", len(bodies))
	}
	assertNoSignedURL(t, bodies)
	if !strings.Contains(bodies[1], "Couldn't fetch that playlist") {
		t.Fatalf("outgoing error response = %s, want generic playlist failure message", bodies[1])
	}
}
