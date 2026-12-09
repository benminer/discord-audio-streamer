package handlers

import (
	"strings"
	"testing"

	"beatbot/controller"
)

// TestColdGuildNilDBDispatchIsGraceful exercises a full guild-shaped interaction
// (guild_id + channel_id) against a Manager whose controller has no database,
// which startup permits (database.New failure continues without persistence).
//
// Before the pre-dispatch guard, dispatch initialized the guild player, which
// read guild settings through the nil database and panicked; the shared recovery
// returned a generic error. A database-dependent command must instead return its
// own "Database is not available" response.
func TestColdGuildNilDBDispatchIsGraceful(t *testing.T) {
	manager := &Manager{Controller: &controller.Controller{}}
	interaction := &Interaction{
		Type:      2,
		GuildID:   "1234567890",
		ChannelID: "0987654321",
		Member:    MemberData{User: UserData{ID: "user-1", Username: "tester"}},
		Data:      InteractionData{Name: "history"},
	}

	response := manager.HandleInteraction(interaction)

	if response.Type != 4 {
		t.Fatalf("response type = %d, want 4", response.Type)
	}
	if !strings.Contains(response.Data.Content, "Database is not available") {
		t.Fatalf("response content = %q, want a database-unavailable response", response.Data.Content)
	}
}
