package handlers

import (
	"strings"
	"testing"

	"beatbot/controller"
)

// nilDBManager is a Manager whose controller has no database, as startup leaves
// it when database.New fails (the bot continues without persistence).
func nilDBManager() *Manager {
	return &Manager{Controller: &controller.Controller{}}
}

func guildInteraction(name string) *Interaction {
	return &Interaction{
		Type:      2,
		GuildID:   "1234567890",
		ChannelID: "0987654321",
		Member:    MemberData{User: UserData{ID: "user-1", Username: "tester"}},
		Data:      InteractionData{Name: name},
	}
}

// TestColdGuildNilDBRoutesAreSyncUnavailable covers guild-shaped interactions
// (guild_id + channel_id) for the player- and database-dependent routes. Before
// the dispatch guard, async routes such as /view and /skip returned a deferred
// Type 5 and then panicked in the worker with no reply, and synchronous routes
// fell to the generic error; all must now return one visible synchronous error.
func TestColdGuildNilDBRoutesAreSyncUnavailable(t *testing.T) {
	for _, name := range []string{
		"view", "skip", "pause", "stop", "volume", "resume", "reset", "shuffle",
		"radio", "loop", "queue", "play", "remove", "clear", "topsongs", "lyrics",
		"request", "announce", "voice-demo", "voices", "charts",
		"neverplay", "favorite", "favorites", "unfavorite", "history", "leaderboard",
	} {
		t.Run(name, func(t *testing.T) {
			resp := nilDBManager().HandleInteraction(guildInteraction(name))
			if resp.Type != 4 {
				t.Fatalf("%s response type = %d, want 4 (synchronous)", name, resp.Type)
			}
			if !strings.Contains(resp.Data.Content, "Database is not available") {
				t.Fatalf("%s content = %q, want a database-unavailable response", name, resp.Data.Content)
			}
		})
	}
}

// TestColdGuildNilDBComponentIsUnavailable covers a guild-shaped message
// component (Type 3), which also initializes the player.
func TestColdGuildNilDBComponentIsUnavailable(t *testing.T) {
	interaction := &Interaction{
		Type:      3,
		GuildID:   "1234567890",
		ChannelID: "0987654321",
		Data:      InteractionData{CustomID: "confirm"},
	}
	resp := nilDBManager().HandleInteraction(interaction)
	if resp.Type != 4 || !strings.Contains(resp.Data.Content, "Database is not available") {
		t.Fatalf("component response = %+v, want a synchronous database-unavailable response", resp)
	}
}

// TestColdGuildNilDBPingStillRuns asserts a persistence-free command still works
// for a guild-shaped interaction.
func TestColdGuildNilDBPingStillRuns(t *testing.T) {
	resp := nilDBManager().HandleInteraction(guildInteraction("ping"))
	if resp.Type != 4 || resp.Data.Content != "Pong! 🏓" {
		t.Fatalf("ping response = %+v, want Type 4 Pong", resp)
	}
}
