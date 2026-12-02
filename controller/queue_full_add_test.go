package controller

import (
	"context"
	"testing"
	"time"

	"beatbot/audio"
	"beatbot/youtube"
)

func TestAddStartsHeadResolutionWhenNotificationBufferFull(t *testing.T) {
	called := make(chan struct{}, 1)
	notifications := make(chan QueueEvent, 1)
	notifications <- QueueEvent{Type: EventAdd}
	p := &GuildPlayer{Queue: &GuildQueue{notifications: notifications}, Player: &audio.Player{}, playbackState: newPlaybackState(), streamResolver: func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		called <- struct{}{}
		return &youtube.YoutubeStream{StreamURL: "https://example.invalid/audio"}, nil
	}}
	p.Add(context.Background(), youtube.VideoResponse{VideoID: "v", Title: "song"}, "user", "token", "app", nil)
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("queued head was never resolved when notification buffer was full")
	}
}
