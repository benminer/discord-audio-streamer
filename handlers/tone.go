package handlers

import (
	"context"
	"fmt"
	"strings"
)

// toneSettingKey is the guild_settings key holding a guild's free-text tone.
// It reuses the existing generic per-guild settings table (no schema change).
const toneSettingKey = "tone"

// maxToneRunes bounds the stored tone so a prompt cannot be flooded.
const maxToneRunes = 200

// toneFor returns the guild's configured tone, or "" when unset or the database
// is unavailable. It never panics on a missing database.
func (manager *Manager) toneFor(guildID string) string {
	if guildID == "" {
		return ""
	}
	db := manager.getDB()
	if db == nil {
		return ""
	}
	tone, err := db.GetGuildSetting(guildID, toneSettingKey)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(tone)
}

// handleTone sets, clears, or reports the guild's free-text tone for
// Gemini-generated interaction replies. It is separate from /announce (which
// controls the spoken TTS voice) and only affects the AI reply text.
func (manager *Manager) handleTone(ctx context.Context, interaction *Interaction) Response {
	db := manager.getDB()
	if db == nil {
		return ephemeralReply("Database is not available.")
	}

	raw := ""
	provided := false
	for _, opt := range interaction.Data.Options {
		if opt.Name == "tone" {
			raw = opt.Value
			provided = true
			break
		}
	}

	if !provided {
		current := manager.toneFor(interaction.GuildID)
		if current == "" {
			return ephemeralReply("No tone set. Use /tone tone:<text> to set one.")
		}
		return ephemeralReply("Current tone: " + current)
	}

	tone := strings.TrimSpace(raw)
	if tone == "" {
		if err := db.SetGuildSetting(interaction.GuildID, toneSettingKey, ""); err != nil {
			return ephemeralReply("Couldn't clear the tone. Try again.")
		}
		return ephemeralReply("Tone cleared. Replies use the default personality.")
	}

	if len([]rune(tone)) > maxToneRunes {
		return ephemeralReply(fmt.Sprintf("Tone is too long (%d characters max).", maxToneRunes))
	}

	if err := db.SetGuildSetting(interaction.GuildID, toneSettingKey, tone); err != nil {
		return ephemeralReply("Couldn't save the tone. Try again.")
	}
	return ephemeralReply("Tone set: " + tone)
}
