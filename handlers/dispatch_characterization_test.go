package handlers

import (
	"strings"
	"testing"
	"time"

	"beatbot/config"
)

// Independent characterization tests for the dispatcher's observable contract.
// These do not touch any file owned by #144 (commands.json,
// handlers/database.go, handlers/handlers.go) and exercise only routes that need
// no controller, network, or config: ParseInteraction, the synchronous ping
// route, the unknown-command default, and the Type-3 component guard.
//
// Bound to origin/main ef36b29 (post-#146/#147).

func TestParseInteractionReturnsNilOnError(t *testing.T) {
	manager := &Manager{}
	interaction, err := manager.ParseInteraction([]byte("{not json"))
	if err == nil {
		t.Fatal("expected an error for malformed JSON")
	}
	if interaction != nil {
		t.Fatalf("expected nil interaction on error, got %+v", interaction)
	}
}

func TestParseInteractionValidPing(t *testing.T) {
	manager := &Manager{}
	interaction, err := manager.ParseInteraction([]byte(`{"type":1}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if interaction == nil {
		t.Fatal("expected a non-nil interaction")
	}
	if interaction.Type != 1 {
		t.Fatalf("interaction.Type = %d, want 1", interaction.Type)
	}
}

func TestHandleInteractionPingIsSyncType4(t *testing.T) {
	manager := &Manager{}
	// Empty GuildID/ChannelID skips the pre-switch GetPlayer, so no controller
	// is required.
	interaction := &Interaction{Type: 2, Data: InteractionData{Name: "ping"}}

	response := manager.HandleInteraction(interaction)

	if response.Type != 4 {
		t.Fatalf("ping response type = %d, want 4", response.Type)
	}
	if response.Data.Content != "Pong! 🏓" {
		t.Fatalf("ping content = %q", response.Data.Content)
	}
}

func TestHandleInteractionUnknownIsSyncType4Ephemeral(t *testing.T) {
	manager := &Manager{}
	interaction := &Interaction{Type: 2, Data: InteractionData{Name: "definitely-not-a-command"}}

	response := manager.HandleInteraction(interaction)

	if response.Type != 4 {
		t.Fatalf("unknown response type = %d, want 4", response.Type)
	}
	if response.Data.Flags != 64 {
		t.Fatalf("unknown response flags = %d, want 64 (ephemeral)", response.Data.Flags)
	}
	if response.Data.Content != "Sorry, I don't know how to handle this type of interaction" {
		t.Fatalf("unknown response content = %q", response.Data.Content)
	}
}

func TestHandleInteractionType3InvalidCustomID(t *testing.T) {
	manager := &Manager{}
	interaction := &Interaction{Type: 3, Data: InteractionData{CustomID: ""}}

	response := manager.HandleInteraction(interaction)

	if response.Type != 4 {
		t.Fatalf("type-3 response type = %d, want 4", response.Type)
	}
	if response.Data.Flags != 64 {
		t.Fatalf("type-3 response flags = %d, want 64 (ephemeral)", response.Data.Flags)
	}
	if response.Data.Content != "Invalid button interaction" {
		t.Fatalf("type-3 response content = %q", response.Data.Content)
	}
}

// TestHandleInteractionType3GuildMismatch covers the second guard in
// handleMessageComponent: a well-formed custom_id whose guild does not match the
// interaction's guild is rejected before any controller access.
func TestHandleInteractionType3GuildMismatch(t *testing.T) {
	manager := &Manager{}
	interaction := &Interaction{
		Type:    3,
		GuildID: "guild-b",
		Data:    InteractionData{CustomID: "np:skip:guild-a"},
	}

	response := manager.HandleInteraction(interaction)

	if response.Type != 4 {
		t.Fatalf("type-3 guild-mismatch response type = %d, want 4", response.Type)
	}
	if response.Data.Flags != 64 {
		t.Fatalf("type-3 guild-mismatch flags = %d, want 64 (ephemeral)", response.Data.Flags)
	}
	if response.Data.Content != "Guild mismatch" {
		t.Fatalf("type-3 guild-mismatch content = %q", response.Data.Content)
	}
}

// TestHandleInteractionType3UnknownAction covers the default branch of
// handleMessageComponent: a well-formed custom_id with a matching guild but an
// unrecognized action is rejected before any controller access.
func TestHandleInteractionType3UnknownAction(t *testing.T) {
	manager := &Manager{}
	interaction := &Interaction{
		Type:    3,
		GuildID: "guild-a",
		Data:    InteractionData{CustomID: "np:bogus:guild-a"},
	}

	response := manager.HandleInteraction(interaction)

	if response.Type != 4 {
		t.Fatalf("type-3 unknown-action response type = %d, want 4", response.Type)
	}
	if response.Data.Flags != 64 {
		t.Fatalf("type-3 unknown-action flags = %d, want 64 (ephemeral)", response.Data.Flags)
	}
	if response.Data.Content != "Unknown button action" {
		t.Fatalf("type-3 unknown-action content = %q", response.Data.Content)
	}
}

// TestHandleInteractionHelpIsDeferredType5 exercises the real deferred `help`
// route offline. Gemini is disabled by config.NewConfig(), so onHelp falls back
// to the static help text, and the outgoing followup is captured by the
// followupSender seam added in #147. It asserts only that the route is deferred
// (Type 5) and that the worker eventually sends a followup -- not the ordering
// of the ack relative to the followup.
func TestHandleInteractionHelpIsDeferredType5(t *testing.T) {
	config.NewConfig()
	config.Config.Gemini.Enabled = false

	sent := make(chan string, 1)
	manager := &Manager{
		AppID: "app",
		followupSender: func(url string, payload []byte) error {
			sent <- string(payload)
			return nil
		},
	}
	interaction := &Interaction{Type: 2, Data: InteractionData{Name: "help"}, Token: "tok"}

	response := manager.HandleInteraction(interaction)
	if response.Type != 5 {
		t.Fatalf("help response type = %d, want 5 (deferred)", response.Type)
	}

	select {
	case payload := <-sent:
		if !strings.Contains(payload, "help") && !strings.Contains(payload, "Music Control") {
			t.Fatalf("help followup payload did not contain the help text: %s", payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("help worker did not send a followup within the deadline")
	}
}

// TestHandleInteractionTopSongsIsDeferredWithSpotifyDisabled exercises the real
// deferred `topsongs` route offline: the worker reads interaction.Data.Options[0]
// then, with Spotify disabled, returns a followup without touching voice state or
// the controller. Verifies option passthrough + the deferred ack.
func TestHandleInteractionTopSongsIsDeferredWithSpotifyDisabled(t *testing.T) {
	config.NewConfig()
	config.Config.Spotify.Enabled = false

	sent := make(chan string, 1)
	manager := &Manager{
		AppID: "app",
		followupSender: func(url string, payload []byte) error {
			sent <- string(payload)
			return nil
		},
	}
	interaction := &Interaction{
		Type: 2,
		Data: InteractionData{
			Name:    "topsongs",
			Options: []InteractionOption{{Name: "artist", Value: "Drake"}},
		},
		Token: "tok",
	}

	response := manager.HandleInteraction(interaction)
	if response.Type != 5 {
		t.Fatalf("topsongs response type = %d, want 5 (deferred)", response.Type)
	}

	select {
	case payload := <-sent:
		if !strings.Contains(payload, "Spotify integration is not enabled") {
			t.Fatalf("topsongs followup payload = %s", payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("topsongs worker did not send a followup within the deadline")
	}
}

// TestHandleInteractionRecommendIsDeferredWithGeminiDisabled exercises the real
// deferred `recommend` route offline: with Gemini disabled the worker returns a
// followup before any database or voice work.
func TestHandleInteractionRecommendIsDeferredWithGeminiDisabled(t *testing.T) {
	config.NewConfig()
	config.Config.Gemini.Enabled = false

	sent := make(chan string, 1)
	manager := &Manager{
		AppID: "app",
		followupSender: func(url string, payload []byte) error {
			sent <- string(payload)
			return nil
		},
	}
	interaction := &Interaction{Type: 2, Data: InteractionData{Name: "recommend"}, Token: "tok"}

	response := manager.HandleInteraction(interaction)
	if response.Type != 5 {
		t.Fatalf("recommend response type = %d, want 5 (deferred)", response.Type)
	}

	select {
	case payload := <-sent:
		if !strings.Contains(payload, "AI recommendations require Gemini") {
			t.Fatalf("recommend followup payload = %s", payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("recommend worker did not send a followup within the deadline")
	}
}
