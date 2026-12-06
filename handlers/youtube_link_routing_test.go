package handlers

import (
	"testing"

	"beatbot/youtube"
)

func TestYouTubeLinkRouting(t *testing.T) {
	for _, tt := range []struct {
		name, link, video string
		playlist          bool
	}{
		{"video with playlist context", "https://www.youtube.com/watch?v=abc123&list=PLdef456&index=3", "abc123", false},
		{"video", "https://youtube.com/watch?v=abc123", "abc123", false},
		{"playlist", "https://www.youtube.com/playlist?list=PLdef456", "", true},
		{"search", "some music", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parsed := youtube.ParseYouTubeURL(tt.link)
			if parsed.VideoID != tt.video || isYouTubePlaylistOnly(parsed) != tt.playlist {
				t.Fatalf("parsed = %+v, playlist route = %v; want video %q, playlist route %v", parsed, isYouTubePlaylistOnly(parsed), tt.video, tt.playlist)
			}
		})
	}
}
