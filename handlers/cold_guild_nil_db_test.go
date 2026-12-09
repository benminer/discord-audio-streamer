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

func isUnavailable(resp Response) bool {
	return resp.Type == 4 && resp.Data.Flags == 64 && strings.Contains(resp.Data.Content, "Database is not available")
}

// TestColdGuildNilDBRecognizedRoutesAreSyncUnavailable covers guild-shaped
// interactions for the player- and database-dependent commands. Before the
// dispatch guard, async routes such as /view and /skip returned a deferred Type 5
// and the worker panicked with no reply; all must return one visible synchronous
// ephemeral error.
func TestColdGuildNilDBRecognizedRoutesAreSyncUnavailable(t *testing.T) {
	for _, name := range []string{
		"view", "skip", "pause", "stop", "volume", "resume", "reset", "shuffle",
		"radio", "loop", "queue", "play", "remove", "clear", "topsongs", "lyrics",
		"request", "announce", "voice-demo", "voices", "neverplay", "favorite",
		"favorites", "unfavorite", "history", "leaderboard", "recommend",
	} {
		t.Run(name, func(t *testing.T) {
			if resp := nilDBManager().HandleInteraction(guildInteraction(name)); !isUnavailable(resp) {
				t.Fatalf("%s response = %+v, want a synchronous ephemeral database-unavailable response", name, resp)
			}
		})
	}
}

// TestColdGuildNilDBDirectMessageRoute is gated the same as a guild route.
func TestColdGuildNilDBDirectMessageRoute(t *testing.T) {
	resp := nilDBManager().HandleInteraction(&Interaction{
		Type:   2,
		Member: MemberData{User: UserData{ID: "user-1", Username: "tester"}},
		Data:   InteractionData{Name: "view"},
	})
	if !isUnavailable(resp) {
		t.Fatalf("dm /view response = %+v, want database-unavailable", resp)
	}
}

// TestColdGuildNilDBUnknownCommandIsDefault asserts an unknown command keeps its
// routing response instead of being masked by a database error.
func TestColdGuildNilDBUnknownCommandIsDefault(t *testing.T) {
	resp := nilDBManager().HandleInteraction(guildInteraction("frobnicate"))
	if resp.Type != 4 || !strings.Contains(resp.Data.Content, "don't know how to handle") {
		t.Fatalf("unknown command response = %+v, want the dispatch default", resp)
	}
}

// TestColdGuildNilDBChartsGate asserts only /charts play:true needs the player,
// in both guild and DM shapes.
func TestColdGuildNilDBChartsGate(t *testing.T) {
	trueOpt := InteractionOption{Name: "play", Value: "true"}
	falseOpt := InteractionOption{Name: "play", Value: "false"}
	for _, tc := range []struct {
		name    string
		guildID string
		options []InteractionOption
		want    bool
	}{
		{"guild absent", "g", nil, false},
		{"guild false", "g", []InteractionOption{falseOpt}, false},
		{"guild true", "g", []InteractionOption{trueOpt}, true},
		{"dm absent", "", nil, false},
		{"dm false", "", []InteractionOption{falseOpt}, false},
		{"dm true", "", []InteractionOption{trueOpt}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			it := &Interaction{Type: 2, GuildID: tc.guildID, Data: InteractionData{Name: "charts", Options: tc.options}}
			if got := interactionNeedsPersistence(it); got != tc.want {
				t.Fatalf("needsPersistence = %v, want %v", got, tc.want)
			}
		})
	}

	// Play mode is gated before dispatch.
	play := &Interaction{Type: 2, GuildID: "g", ChannelID: "c", Data: InteractionData{Name: "charts", Options: []InteractionOption{trueOpt}}}
	if resp := nilDBManager().HandleInteraction(play); !isUnavailable(resp) {
		t.Fatalf("charts play:true dispatch = %+v, want database-unavailable", resp)
	}
}

// TestColdGuildNilDBComponentGate asserts validation runs before the persistence
// gate: a valid playback button is gated, while invalid, mismatched and unknown
// buttons keep their own component responses.
func TestColdGuildNilDBComponentGate(t *testing.T) {
	const guild = "1234567890"
	for _, tc := range []struct {
		name     string
		customID string
		guildID  string
		want     bool
	}{
		{"valid skip", "np:skip:" + guild, guild, true},
		{"valid playpause", "np:playpause:" + guild, guild, true},
		{"valid stop", "np:stop:" + guild, guild, true},
		{"invalid id", "confirm", guild, false},
		{"guild mismatch", "np:skip:other", guild, false},
		{"unknown action", "np:frobnicate:" + guild, guild, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			it := &Interaction{Type: 3, GuildID: tc.guildID, Data: InteractionData{CustomID: tc.customID}}
			if got := interactionNeedsPersistence(it); got != tc.want {
				t.Fatalf("needsPersistence = %v, want %v", got, tc.want)
			}
		})
	}

	valid := &Interaction{Type: 3, GuildID: guild, Data: InteractionData{CustomID: "np:skip:" + guild}}
	if resp := nilDBManager().HandleInteraction(valid); !isUnavailable(resp) {
		t.Fatalf("valid button dispatch = %+v, want database-unavailable", resp)
	}

	for _, tc := range []struct{ customID, want string }{
		{"confirm", "Invalid button interaction"},
		{"np:skip:other", "Guild mismatch"},
		{"np:frobnicate:" + guild, "Unknown button action"},
	} {
		resp := nilDBManager().HandleInteraction(&Interaction{Type: 3, GuildID: guild, Data: InteractionData{CustomID: tc.customID}})
		if resp.Type != 4 || resp.Data.Flags != 64 || !strings.Contains(resp.Data.Content, tc.want) {
			t.Fatalf("%q response = %+v, want ephemeral %q", tc.customID, resp, tc.want)
		}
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
