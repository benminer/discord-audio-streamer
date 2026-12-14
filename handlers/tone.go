package handlers

import (
	"context"
	"fmt"
	"strings"
	"sync"

	sentry "github.com/getsentry/sentry-go"
	log "github.com/sirupsen/logrus"

	"beatbot/sentryhelper"
)

// toneSettingKey is the guild_settings key holding a guild's free-text tone.
// It reuses the existing generic per-guild settings table (no schema change).
const toneSettingKey = "tone"

// maxToneRunes bounds the stored tone so a prompt cannot be flooded.
const maxToneRunes = 200

// toneFor reads a guild's configured tone, or "" when unset or the database is
// unavailable. It never panics on a missing database.
func (manager *Manager) toneFor(guildID string) string {
	tone, _ := manager.readTone(context.Background(), guildID)
	return tone
}

// readTone reads the guild tone with ctx, distinguishing a read error from
// absence. A canceled or expired ctx returns the context error rather than
// blocking, so a contended SQLite read cannot stall the caller past its deadline.
func (manager *Manager) readTone(ctx context.Context, guildID string) (string, error) {
	if guildID == "" {
		return "", nil
	}
	db := manager.getDB()
	if db == nil {
		return "", nil
	}
	tone, err := db.GetGuildSettingContext(ctx, guildID, toneSettingKey)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(tone), nil
}

// writeTone persists a guild's tone. Tests override the writer; otherwise it uses
// the database. It returns nil when the database is unavailable.
func (manager *Manager) writeTone(guildID, value string) error {
	if manager.toneWriter != nil {
		return manager.toneWriter(guildID, value)
	}
	db := manager.getDB()
	if db == nil {
		return nil
	}
	return db.SetGuildSetting(guildID, toneSettingKey, value)
}

// toneResolver returns a memoized, lazy tone resolver for a guild. It performs
// at most one database read, and only when a prompt is actually built, so
// commands that never generate text (e.g. /ping) do no tone lookup. The building
// context is used for the read, so the lookup honors that context's deadline.
func (manager *Manager) toneResolver(guildID string) func(context.Context) string {
	var once sync.Once
	var tone string
	return func(ctx context.Context) string {
		once.Do(func() {
			if manager.toneLookup != nil {
				tone = manager.toneLookup(guildID)
				return
			}
			tone, _ = manager.readTone(ctx, guildID)
		})
		return tone
	}
}

// handleTone sets, clears, or reports the guild's free-text tone for
// Gemini-generated interaction replies. It is separate from /announce (which
// controls the spoken TTS voice) and only affects the AI reply text.
//
// It runs as a deferred worker: the acknowledgement has already been sent, so a
// contended SQLite call cannot delay Discord's response, and the confirmed
// result is delivered as a follow-up. Any member who can invoke /tone may change
// it, matching the original #3 behaviour; there is no admin gate.
func (manager *Manager) handleTone(ctx context.Context, transaction *sentry.Span, interaction *Interaction) {
	defer func() {
		if err := recover(); err != nil {
			sentryhelper.CaptureException(ctx, fmt.Errorf("panic in handleTone: %v", err))
			transaction.Status = sentry.SpanStatusInternalError
		}
		transaction.Finish()
	}()

	db := manager.getDB()
	if db == nil {
		manager.SendRequest(interaction, "Database is not available.", true)
		return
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
		tone, err := manager.readTone(ctx, interaction.GuildID)
		if err != nil {
			manager.SendRequest(interaction, "Couldn't read the tone right now.", true)
			return
		}
		if tone == "" {
			manager.SendRequest(interaction, "No tone set. Use /tone tone:<text> to set one.", true)
			return
		}
		manager.SendRequest(interaction, "Current tone: "+tone, true)
		return
	}

	tone := strings.TrimSpace(raw)
	if len([]rune(tone)) > maxToneRunes {
		manager.SendRequest(interaction, fmt.Sprintf("Tone is too long (%d characters max).", maxToneRunes), true)
		return
	}

	if err := manager.writeTone(interaction.GuildID, tone); err != nil {
		log.Errorf("failed to save guild tone: %v", err)
		manager.SendRequest(interaction, "Couldn't save the tone. Try again.", true)
		return
	}
	if tone == "" {
		manager.SendRequest(interaction, "Tone cleared. Replies use the default personality.", true)
		return
	}
	manager.SendRequest(interaction, "Tone set: "+tone, true)
}
