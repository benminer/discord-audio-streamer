package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"beatbot/applemusic"
	"beatbot/audio"
	"beatbot/controller"
	"beatbot/youtube"
	log "github.com/sirupsen/logrus"
)

type followupRoundTripper func(*http.Request) (*http.Response, error)

func (transport followupRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

type closeTrackingBody struct {
	reader *strings.Reader
	closed bool
}

func (body *closeTrackingBody) Read(p []byte) (int, error) { return body.reader.Read(p) }
func (body *closeTrackingBody) Close() error {
	body.closed = true
	return nil
}

type synchronizedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (buffer *synchronizedBuffer) Write(data []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.buf.Write(data)
}

func (buffer *synchronizedBuffer) snapshot() string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.buf.String()
}

type artistFollowupCall struct {
	url     string
	payload []byte
}

type artistEnqueueCall struct {
	player *controller.GuildPlayer
	video  youtube.VideoResponse
	userID string
	token  string
	appID  string
}

type artistHandlerCapture struct {
	mu        sync.Mutex
	followups []artistFollowupCall
	enqueues  []artistEnqueueCall
	queries   []string
}

func (capture *artistHandlerCapture) addQuery(query string) {
	capture.mu.Lock()
	capture.queries = append(capture.queries, query)
	capture.mu.Unlock()
}

func (capture *artistHandlerCapture) querySnapshot() []string {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	return append([]string(nil), capture.queries...)
}

func (capture *artistHandlerCapture) contents(t *testing.T) []string {
	t.Helper()
	contents := make([]string, 0, len(capture.followups))
	for _, call := range capture.followups {
		var body struct {
			Content string `json:"content"`
		}
		if err := json.Unmarshal(call.payload, &body); err != nil {
			t.Fatalf("followup payload %q is invalid JSON: %v", call.payload, err)
		}
		contents = append(contents, body.Content)
	}
	return contents
}

func runArtistHandler(t *testing.T, lookup func(context.Context, string, string) (*applemusic.ArtistTopSongs, error), search func(context.Context, string) []youtube.VideoResponse) (*controller.GuildPlayer, *artistHandlerCapture) {
	return runArtistHandlerWithContext(t, context.Background(), lookup, search)
}

func runArtistHandlerWithContext(t *testing.T, ctx context.Context, lookup func(context.Context, string, string) (*applemusic.ArtistTopSongs, error), search func(context.Context, string) []youtube.VideoResponse) (*controller.GuildPlayer, *artistHandlerCapture) {
	t.Helper()
	capture := &artistHandlerCapture{}
	player := &controller.GuildPlayer{Queue: &controller.GuildQueue{}, Player: &audio.Player{}}
	manager := &Manager{
		AppID:                  "app",
		Controller:             &controller.Controller{},
		appleMusicArtistLookup: lookup,
		youtubeSearch: func(ctx context.Context, query string) []youtube.VideoResponse {
			capture.addQuery(query)
			return search(ctx, query)
		},
		followupSender: func(url string, payload []byte) error {
			capture.followups = append(capture.followups, artistFollowupCall{url: url, payload: append([]byte(nil), payload...)})
			return nil
		},
		enqueueTrack: func(_ context.Context, queuedPlayer *controller.GuildPlayer, video youtube.VideoResponse, userID, token, appID string) {
			capture.enqueues = append(capture.enqueues, artistEnqueueCall{
				player: queuedPlayer,
				video:  video,
				userID: userID,
				token:  token,
				appID:  appID,
			})
		},
	}
	interaction := &Interaction{Token: "token", GuildID: "guild", Member: MemberData{User: UserData{ID: "user", Username: "tester"}}}
	manager.handleAppleMusicArtist(ctx, interaction, player, applemusic.AppleMusicRequest{Country: "us", ArtistID: "artist-id"})
	return player, capture
}

func assertFollowupURL(t *testing.T, call artistFollowupCall) {
	t.Helper()
	if call.url != "https://discord.com/api/v10/webhooks/app/token" {
		t.Fatalf("followup URL = %q, want webhook URL for test interaction", call.url)
	}
}

func TestHandleAppleMusicArtistQueuesMatchedTopSongs(t *testing.T) {
	player, capture := runArtistHandler(t,
		func(_ context.Context, country, artistID string) (*applemusic.ArtistTopSongs, error) {
			if country != "us" || artistID != "artist-id" {
				t.Fatalf("artist lookup args = (%q, %q)", country, artistID)
			}
			return &applemusic.ArtistTopSongs{Artist: "Drake", Tracks: []applemusic.TrackInfo{
				{Title: "WAIT FOR U (feat. Drake & Tems)", Artists: []string{"Future"}},
				{Title: "Best I Ever Had", Artists: []string{"Drake"}},
			}}, nil
		},
		func(_ context.Context, query string) []youtube.VideoResponse {
			switch query {
			case "Future - WAIT FOR U (feat. Drake & Tems)":
				return []youtube.VideoResponse{{VideoID: "video-1", Title: "One More Time"}}
			case "Drake - Best I Ever Had":
				return []youtube.VideoResponse{{VideoID: "video-2", Title: "Best I Ever Had"}}
			default:
				t.Errorf("unexpected YouTube query %q", query)
				return nil
			}
		},
	)
	queries := strings.Join(capture.querySnapshot(), "\n")
	if !strings.Contains(queries, "Future - WAIT FOR U (feat. Drake & Tems)") || !strings.Contains(queries, "Drake - Best I Ever Had") {
		t.Fatalf("YouTube queries = %q, want feature-track and solo-track artist queries", queries)
	}
	if len(capture.enqueues) != 2 || capture.enqueues[0].video.VideoID != "video-1" || capture.enqueues[1].video.VideoID != "video-2" {
		t.Fatalf("enqueue order = %+v, want [video-1, video-2] in artist track order", capture.enqueues)
	}
	call := capture.enqueues[0]
	if call.player != player || call.userID != "user" || call.token != "token" || call.appID != "app" {
		t.Fatalf("enqueue call context = %+v, want current player/user/interaction", call)
	}
	if len(player.GetQueueSnapshot()) != 0 {
		t.Fatal("test enqueue seam unexpectedly mutated the real player queue")
	}
	if len(capture.followups) != 2 {
		t.Fatalf("followups = %d, want initial acknowledgement and summary", len(capture.followups))
	}
	assertFollowupURL(t, capture.followups[0])
	assertFollowupURL(t, capture.followups[1])
	contents := capture.contents(t)
	if !strings.Contains(contents[0], "Found an Apple Music artist") || !strings.Contains(contents[1], "Adding 2/2 tracks") || !strings.Contains(contents[1], "artist **Drake**") || strings.Contains(contents[1], "artist **Future**") {
		t.Fatalf("followup order/content mislabels page artist from featured lead track: %v", contents)
	}
}

func TestHandleAppleMusicArtistReportsPartialSearchFailureAndQueuesMatches(t *testing.T) {
	player, capture := runArtistHandler(t,
		func(context.Context, string, string) (*applemusic.ArtistTopSongs, error) {
			return &applemusic.ArtistTopSongs{Artist: "Daft Punk", Tracks: []applemusic.TrackInfo{
				{Title: "One More Time", Artists: []string{"Daft Punk"}},
				{Title: "Around the World", Artists: []string{"Daft Punk"}},
			}}, nil
		},
		func(_ context.Context, query string) []youtube.VideoResponse {
			if query == "Daft Punk - Around the World" {
				return nil
			}
			return []youtube.VideoResponse{{VideoID: "video-1", Title: "One More Time"}}
		},
	)
	queries := capture.querySnapshot()
	if len(queries) != 2 || !strings.Contains(strings.Join(queries, "\n"), "Daft Punk - One More Time") || !strings.Contains(strings.Join(queries, "\n"), "Daft Punk - Around the World") {
		t.Fatalf("YouTube queries = %v, want both artist track queries", queries)
	}
	if len(capture.enqueues) != 1 || capture.enqueues[0].video.VideoID != "video-1" || capture.enqueues[0].player != player {
		t.Fatalf("enqueue calls = %+v, want only matched video-1 for player", capture.enqueues)
	}
	if len(capture.followups) != 2 {
		t.Fatalf("followups = %d, want acknowledgement and partial-result summary", len(capture.followups))
	}
	assertFollowupURL(t, capture.followups[0])
	assertFollowupURL(t, capture.followups[1])
	contents := capture.contents(t)
	if !strings.Contains(contents[0], "Found an Apple Music artist") || !strings.Contains(contents[1], "Adding 1/2 tracks") || !strings.Contains(contents[1], "Couldn't find 1 tracks on YouTube") {
		t.Fatalf("followups do not report partial result in order: %v", contents)
	}
	if len(player.GetQueueSnapshot()) != 0 {
		t.Fatal("test enqueue seam unexpectedly mutated the real player queue")
	}
}

func TestHandleAppleMusicArtistLookupErrorDoesNotQueue(t *testing.T) {
	player, capture := runArtistHandler(t,
		func(context.Context, string, string) (*applemusic.ArtistTopSongs, error) {
			return nil, io.ErrUnexpectedEOF
		},
		func(context.Context, string) []youtube.VideoResponse {
			t.Error("YouTube search called after Apple Music lookup failed")
			return nil
		},
	)
	if queries := capture.querySnapshot(); len(queries) != 0 || len(capture.enqueues) != 0 {
		t.Fatalf("queries/enqueues after lookup failure = %v/%+v, want none", queries, capture.enqueues)
	}
	if len(player.GetQueueSnapshot()) != 0 {
		t.Fatal("lookup failure changed the real player queue")
	}
	if len(capture.followups) != 2 {
		t.Fatalf("followups = %d, want acknowledgement and user-facing lookup error", len(capture.followups))
	}
	assertFollowupURL(t, capture.followups[0])
	assertFollowupURL(t, capture.followups[1])
	contents := capture.contents(t)
	if !strings.Contains(contents[0], "Found an Apple Music artist") || !strings.Contains(contents[1], "Couldn't fetch that artist's top songs. Please try again shortly.") {
		t.Fatalf("missing ordered user-facing artist lookup error: %v", contents)
	}
}

func TestHandleAppleMusicArtistLookupTimeoutCleansUpWithoutSearchOrEnqueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	player, capture := runArtistHandlerWithContext(t, ctx,
		func(ctx context.Context, _, _ string) (*applemusic.ArtistTopSongs, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
		func(context.Context, string) []youtube.VideoResponse {
			t.Error("YouTube search called after artist lookup timeout")
			return nil
		},
	)
	if queries := capture.querySnapshot(); len(queries) != 0 || len(capture.enqueues) != 0 {
		t.Fatalf("queries/enqueues after timeout = %v/%+v, want none", queries, capture.enqueues)
	}
	if len(player.GetQueueSnapshot()) != 0 {
		t.Fatal("timeout changed the real player queue")
	}
	contents := capture.contents(t)
	if len(contents) != 2 || !strings.Contains(contents[1], "Couldn't fetch that artist's top songs") {
		t.Fatalf("followups after timeout = %v, want acknowledgement then generic error", contents)
	}
}

func TestHandleAppleMusicArtistFollowupTransportErrorDoesNotPanicOrDropQueue(t *testing.T) {
	player := &controller.GuildPlayer{Queue: &controller.GuildQueue{}, Player: &audio.Player{}}
	var followupCalls []artistFollowupCall
	var enqueued []youtube.VideoResponse
	manager := &Manager{
		AppID:      "app",
		Controller: &controller.Controller{},
		appleMusicArtistLookup: func(context.Context, string, string) (*applemusic.ArtistTopSongs, error) {
			return &applemusic.ArtistTopSongs{Artist: "Daft Punk", Tracks: []applemusic.TrackInfo{{Title: "One More Time", Artists: []string{"Daft Punk"}}}}, nil
		},
		youtubeSearch: func(context.Context, string) []youtube.VideoResponse {
			return []youtube.VideoResponse{{VideoID: "video-1", Title: "One More Time"}}
		},
		followupSender: func(url string, payload []byte) error {
			followupCalls = append(followupCalls, artistFollowupCall{url: url, payload: append([]byte(nil), payload...)})
			return errors.New("simulated Discord transport failure")
		},
		enqueueTrack: func(_ context.Context, gotPlayer *controller.GuildPlayer, video youtube.VideoResponse, _, _, _ string) {
			if gotPlayer != player {
				t.Errorf("enqueue player = %p, want %p", gotPlayer, player)
			}
			enqueued = append(enqueued, video)
		},
	}
	interaction := &Interaction{Token: "token", GuildID: "guild", Member: MemberData{User: UserData{ID: "user", Username: "tester"}}}
	manager.handleAppleMusicArtist(context.Background(), interaction, player, applemusic.AppleMusicRequest{Country: "us", ArtistID: "artist-id"})
	if len(followupCalls) != 2 {
		t.Fatalf("followup sender calls = %d, want acknowledgement and summary despite transport failure", len(followupCalls))
	}
	for _, call := range followupCalls {
		assertFollowupURL(t, call)
	}
	if len(enqueued) != 1 || enqueued[0].VideoID != "video-1" {
		t.Fatalf("enqueued videos after followup transport error = %+v, want video-1", enqueued)
	}
	if len(player.GetQueueSnapshot()) != 0 {
		t.Fatal("test enqueue seam unexpectedly mutated the real player queue")
	}
}

func TestSendRequestInjectedHTTPClientTransportErrorRedactsWebhookToken(t *testing.T) {
	const token = "synthetic-webhook-token-secret"
	logs := &synchronizedBuffer{}
	logger := log.StandardLogger()
	previousOutput := logger.Out
	logger.SetOutput(logs)
	t.Cleanup(func() { logger.SetOutput(previousOutput) })

	requestCount := 0
	manager := &Manager{
		AppID: "app",
		followupClient: &http.Client{Transport: followupRoundTripper(func(request *http.Request) (*http.Response, error) {
			requestCount++
			if request.Method != http.MethodPost || request.URL.String() != "https://discord.com/api/v10/webhooks/app/"+token {
				t.Errorf("default followup request = %s %s, want synthetic webhook POST", request.Method, request.URL)
			}
			return nil, errors.New("transport failed while sending /webhooks/app/" + token)
		})},
	}
	manager.SendRequest(&Interaction{Token: token}, "test body", true)
	if requestCount != 1 {
		t.Fatalf("HTTP attempts = %d, want 1", requestCount)
	}
	logOutput := logs.snapshot()
	if !strings.Contains(logOutput, "Error sending followup") {
		t.Fatalf("expected generic followup transport error log, got: %s", logOutput)
	}
	if strings.Contains(logOutput, token) {
		t.Fatalf("followup logs leaked synthetic webhook token: %s", logOutput)
	}
}

func TestSendRequestInjectedHTTPClientClosesSuccessfulResponseBody(t *testing.T) {
	body := &closeTrackingBody{reader: strings.NewReader("ok")}
	requestCount := 0
	manager := &Manager{
		AppID: "app",
		followupClient: &http.Client{Transport: followupRoundTripper(func(request *http.Request) (*http.Response, error) {
			requestCount++
			if request.Method != http.MethodPost || request.URL.String() != "https://discord.com/api/v10/webhooks/app/token" {
				t.Errorf("default followup request = %s %s, want webhook POST", request.Method, request.URL)
			}
			if request.Header.Get("Content-Type") != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", request.Header.Get("Content-Type"))
			}
			payload, err := io.ReadAll(request.Body)
			if err != nil {
				t.Errorf("read request payload: %v", err)
			}
			if string(payload) != `{"content":"ok","flags":64}` {
				t.Errorf("webhook payload = %s, want content and ephemeral flag", payload)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: body, Request: request}, nil
		})},
	}
	manager.SendRequest(&Interaction{Token: "token"}, "ok", true)
	if requestCount != 1 {
		t.Fatalf("HTTP attempts = %d, want 1", requestCount)
	}
	if !body.closed {
		t.Fatal("successful webhook response body was not closed")
	}
}
