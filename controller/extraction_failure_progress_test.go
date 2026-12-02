package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"beatbot/audio"
	"beatbot/youtube"
	"github.com/bwmarrin/discordgo"
)

func TestIdleQueueAdvancesAfterHeadExtractionFailure(t *testing.T) {
	head := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "head"}, streamReady: make(chan struct{})}
	next := &GuildQueueItem{Video: youtube.VideoResponse{VideoID: "next"}, streamReady: make(chan struct{})}
	channelID := "voice"
	p := &GuildPlayer{Queue: &GuildQueue{Items: []*GuildQueueItem{head, next}}, Player: &audio.Player{}, playbackState: newPlaybackState(), VoiceConnection: &discordgo.VoiceConnection{}, VoiceChannelID: &channelID,
		streamResolver: func(_ context.Context, v youtube.VideoResponse) (*youtube.YoutubeStream, error) {
			if v.VideoID == "head" {
				return nil, errors.New("synthetic extractor failure")
			}
			return &youtube.YoutubeStream{VideoID: v.VideoID, StreamURL: "https://example.invalid/audio"}, nil
		}}
	p.handleAdd(QueueEvent{Type: EventAdd, Item: head})
	select {
	case <-head.streamReady:
	case <-time.After(time.Second):
		t.Fatal("head extraction never settled")
	}
	p.handleAdd(QueueEvent{Type: EventAdd, Item: next})
	select {
	case <-next.streamReady:
	case <-time.After(time.Second):
		t.Fatal("successor extraction never settled")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if p.GetNext() != head {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("failed head remains queued, blocking its resolved successor")
}
