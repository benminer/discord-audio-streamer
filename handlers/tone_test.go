package handlers

import (
	"context"
	"strings"
	"testing"
)

func TestHandleToneSetsReadsAndClears(t *testing.T) {
	f := newTestFixture()
	t.Cleanup(func() { _ = f.db.Close() })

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
	t.Cleanup(func() { _ = f.db.Close() })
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
	t.Cleanup(func() { _ = f.db.Close() })
	if got := f.manager.toneFor("never-set"); got != "" {
		t.Fatalf("toneFor(unset) = %q, want empty", got)
	}
	if got := f.manager.toneFor(""); got != "" {
		t.Fatalf("toneFor(empty guild) = %q, want empty", got)
	}
}

// TestPingDoesNotLookUpTone proves the tone resolver is lazy: a command that
// never generates text performs no tone lookup, so database contention cannot
// delay the acknowledgement.
func TestPingDoesNotLookUpTone(t *testing.T) {
	calls := 0
	m := &Manager{
		Hints:      NewHints(),
		toneLookup: func(string) string { calls++; return "should-not-be-read" },
	}

	resp := m.HandleInteraction(&Interaction{Type: 2, Data: InteractionData{Name: "ping"}})
	if resp.Type != 4 {
		t.Fatalf("ping response type = %d, want 4", resp.Type)
	}
	if calls != 0 {
		t.Fatalf("ping performed %d tone lookups, want 0", calls)
	}
}

func TestToneResolverMemoizes(t *testing.T) {
	calls := 0
	m := &Manager{toneLookup: func(string) string { calls++; return "dry" }}

	resolve := m.toneResolver("guild-memo")
	if got := resolve(); got != "dry" {
		t.Fatalf("resolve() = %q, want dry", got)
	}
	if got := resolve(); got != "dry" {
		t.Fatalf("resolve() second = %q, want dry", got)
	}
	if calls != 1 {
		t.Fatalf("toneLookup calls = %d, want 1 (memoized)", calls)
	}
}
