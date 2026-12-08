package handlers

import (
	"context"

	log "github.com/sirupsen/logrus"

	"beatbot/discord"
	"beatbot/sentryhelper"
)

// handleMessageComponent handles button click interactions (Type 3).
//
// Extracted verbatim from misc.go as the first independent slice of the handler
// dispatch refactor (Option A): the component route is separated from the
// command-family helpers. Behaviour is unchanged.
func (manager *Manager) handleMessageComponent(interaction *Interaction) Response {
	ctx := context.Background()

	// Parse the custom ID to get the action
	action, guildID, ok := discord.ParseButtonCustomID(interaction.Data.CustomID)
	if !ok {
		log.Errorf("Invalid button custom_id: %s", interaction.Data.CustomID)
		return Response{
			Type: 4,
			Data: ResponseData{
				Content: "Invalid button interaction",
				Flags:   64,
			},
		}
	}

	// Verify guild ID matches
	if guildID != interaction.GuildID {
		log.Errorf("Guild ID mismatch: button for %s, interaction from %s", guildID, interaction.GuildID)
		return Response{
			Type: 4,
			Data: ResponseData{
				Content: "Guild mismatch",
				Flags:   64,
			},
		}
	}

	log.Debugf("Button clicked: %s in guild %s", action, guildID)

	// Route to appropriate handler based on action
	switch action {
	case "playpause":
		// Toggle between pause and resume based on current state
		player := manager.Controller.GetPlayer(guildID)
		if player.Player.IsPaused() {
			return manager.handleResume(ctx, interaction)
		}
		return manager.handlePause(ctx, interaction)
	case "skip":
		// Create a minimal transaction for skip
		ctx, transaction := sentryhelper.StartCommandTransaction(
			ctx,
			"button_skip",
			interaction.GuildID,
			interaction.Member.User.ID,
		)
		defer transaction.Finish()
		return manager.handleSkip(ctx, transaction, interaction)
	case "stop":
		return manager.handlePause(ctx, interaction)
	default:
		log.Errorf("Unknown button action: %s", action)
		return Response{
			Type: 4,
			Data: ResponseData{
				Content: "Unknown button action",
				Flags:   64,
			},
		}
	}
}
