package handlers

import (
	"context"
	"strings"
	"testing"
)

func TestHandleToneSetsReadsAndClears(t *testing.T) {
	f := newTestFixture()

	// Set a tone.
	set := &Interaction{Type: 2, GuildID: "guild-tone", Data: InteractionData{
		Name:    "tone",
		Options: []InteractionOption{{Name: "tone", Value: "dry and understated"}},
	}}
	resp := f.manager.handleTone(context.Background(), set)
	if resp.Type != 4 || resp.Data.Flags != 64 {
		t.Fatalf("set reply = %+v, want ephemeral Type 4", resp)
	}
	if got := f.manager.toneFor("guild-tone"); got != "dry and understated" {
		t.Fatalf("toneFor after set = %q", got)
	}

	// View the tone (no option).
	view := &Interaction{Type: 2, GuildID: "guild-tone", Data: InteractionData{Name: "tone"}}
	resp = f.manager.handleTone(context.Background(), view)
	if !strings.Contains(resp.Data.Content, "dry and understated") {
		t.Fatalf("view reply = %q", resp.Data.Content)
	}

	// Clear the tone (whitespace-only option).
	clear := &Interaction{Type: 2, GuildID: "guild-tone", Data: InteractionData{
		Name:    "tone",
		Options: []InteractionOption{{Name: "tone", Value: "   "}},
	}}
	resp = f.manager.handleTone(context.Background(), clear)
	if got := f.manager.toneFor("guild-tone"); got != "" {
		t.Fatalf("toneFor after clear = %q, want empty", got)
	}
	if resp.Type != 4 {
		t.Fatalf("clear reply type = %d, want 4", resp.Type)
	}
}

func TestHandleToneRejectsTooLong(t *testing.T) {
	f := newTestFixture()
	long := strings.Repeat("x", maxToneRunes+1)

	interaction := &Interaction{Type: 2, GuildID: "guild-tone-long", Data: InteractionData{
		Name:    "tone",
		Options: []InteractionOption{{Name: "tone", Value: long}},
	}}
	resp := f.manager.handleTone(context.Background(), interaction)

	if !strings.Contains(resp.Data.Content, "too long") {
		t.Fatalf("long-tone reply = %q", resp.Data.Content)
	}
	if got := f.manager.toneFor("guild-tone-long"); got != "" {
		t.Fatalf("an over-long tone must not be stored, got %q", got)
	}
}

func TestToneForUnsetAndUnknownGuild(t *testing.T) {
	f := newTestFixture()
	if got := f.manager.toneFor("never-set"); got != "" {
		t.Fatalf("toneFor(unset) = %q, want empty", got)
	}
	if got := f.manager.toneFor(""); got != "" {
		t.Fatalf("toneFor(empty guild) = %q, want empty", got)
	}
}
