package controller

import (
	"testing"

	"beatbot/audio"
)

func TestSetNextRejectsPriorGeneration(t *testing.T) {
	ps := newPlaybackState()
	ps.SetNext(&SongInfo{VideoID: "first"})
	old := ps.StartRegen()
	ps.SetNext(&SongInfo{VideoID: "replacement"})
	if ps.SetTTSBuffer(old, &audio.TTSPlayback{}) {
		t.Fatal("accepted synthesis for the previous next song")
	}
	if ps.HasTTS() {
		t.Fatal("stale synthesis remained available")
	}
	current := ps.StartRegen()
	if !ps.SetTTSBuffer(current, &audio.TTSPlayback{}) {
		t.Fatal("rejected synthesis for the current next song")
	}
}
