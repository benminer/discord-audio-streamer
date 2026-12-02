package handlers

import (
	"errors"
	"strings"
	"testing"
)

func TestYouTubeLookupFailureMessagesRedactUpstreamDetails(t *testing.T) {
	const secret = "https://signed.example.com/stream?api_key=SECRETKEY123"

	videoMessage := youtubeVideoLookupFailureMessage()
	playlistMessage := youtubePlaylistLookupFailureMessage(errors.New("upstream request failed for " + secret))
	for name, message := range map[string]string{"video": videoMessage, "playlist": playlistMessage} {
		t.Run(name, func(t *testing.T) {
			if strings.Contains(message, "signed.example.com") || strings.Contains(message, "SECRETKEY123") {
				t.Fatalf("user-facing message leaked upstream details: %q", message)
			}
		})
	}
	if got := youtubePlaylistLookupFailureMessage(errors.New("playlist not found")); got != "That playlist doesn't exist or has been deleted." {
		t.Fatalf("known not-found classification = %q", got)
	}
}
