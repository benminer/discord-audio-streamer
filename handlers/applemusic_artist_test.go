package handlers

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"beatbot/applemusic"
	"beatbot/audio"
	"beatbot/controller"
	"beatbot/youtube"
)

type followupCaptureTransport struct {
	bodies []string
}

func (tr *followupCaptureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	data, _ := io.ReadAll(req.Body)
	tr.bodies = append(tr.bodies, string(data))
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
}

func runArtistHandler(t *testing.T, lookup func(context.Context, string, string) (*applemusic.ArtistTopSongs, error), search func(context.Context, string) []youtube.VideoResponse) (*controller.GuildPlayer, *followupCaptureTransport) {
	t.Helper()
	transport := &followupCaptureTransport{}
	oldTransport := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })

	player := &controller.GuildPlayer{Queue: &controller.GuildQueue{}, Player: &audio.Player{}}
	manager := &Manager{
		AppID:                  "app",
		Controller:             &controller.Controller{},
		appleMusicArtistLookup: lookup,
		youtubeSearch:          search,
	}
	interaction := &Interaction{Token: "token", GuildID: "guild", Member: MemberData{User: UserData{ID: "user", Username: "tester"}}}
	manager.handleAppleMusicArtist(context.Background(), interaction, player, applemusic.AppleMusicRequest{Country: "us", ArtistID: "artist-id"})
	return player, transport
}

func TestHandleAppleMusicArtistQueuesMatchedTopSongs(t *testing.T) {
	player, followups := runArtistHandler(t,
		func(_ context.Context, country, artistID string) (*applemusic.ArtistTopSongs, error) {
			if country != "us" || artistID != "artist-id" {
				t.Fatalf("artist lookup args = (%q, %q)", country, artistID)
			}
			return &applemusic.ArtistTopSongs{Artist: "Drake", Tracks: []applemusic.TrackInfo{{Title: "WAIT FOR U (feat. Drake & Tems)", Artists: []string{"Future"}}}}, nil
		},
		func(_ context.Context, query string) []youtube.VideoResponse {
			if query != "Future - WAIT FOR U (feat. Drake & Tems)" {
				t.Errorf("YouTube query = %q, want primary track artist and title", query)
			}
			return []youtube.VideoResponse{{VideoID: "video-1", Title: "One More Time"}}
		},
	)
	queued := player.GetQueueSnapshot()
	if len(queued) != 1 || queued[0].Video.VideoID != "video-1" {
		t.Fatalf("queued items = %+v, want video-1", queued)
	}
	if joined := strings.Join(followups.bodies, "\n"); !strings.Contains(joined, "artist **Drake**") || strings.Contains(joined, "artist **Future**") {
		t.Fatalf("artist summary mislabels the requested artist from the featured lead track: %s", joined)
	}
}

func TestHandleAppleMusicArtistReportsPartialSearchFailureAndQueuesMatches(t *testing.T) {
	player, followups := runArtistHandler(t,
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
	queued := player.GetQueueSnapshot()
	if len(queued) != 1 || queued[0].Video.VideoID != "video-1" {
		t.Fatalf("queued items = %+v, want only video-1", queued)
	}
	joined := strings.Join(followups.bodies, "\n")
	if !strings.Contains(joined, `"content":"Adding 1/2 tracks`) || !strings.Contains(joined, "Couldn't find 1 tracks on YouTube") {
		t.Fatalf("followups do not report partial result: %s", joined)
	}
}

func TestHandleAppleMusicArtistLookupErrorDoesNotQueue(t *testing.T) {
	player, followups := runArtistHandler(t,
		func(context.Context, string, string) (*applemusic.ArtistTopSongs, error) {
			return nil, io.ErrUnexpectedEOF
		},
		func(context.Context, string) []youtube.VideoResponse {
			t.Error("YouTube search called after Apple Music lookup failed")
			return nil
		},
	)
	if queued := player.GetQueueSnapshot(); len(queued) != 0 {
		t.Fatalf("queued %d tracks after lookup failure", len(queued))
	}
	if !strings.Contains(strings.Join(followups.bodies, "\n"), "Couldn't fetch that artist's top songs. Please try again shortly.") {
		t.Fatalf("missing user-facing artist lookup error: %v", followups.bodies)
	}
}
