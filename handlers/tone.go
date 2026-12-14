package handlers

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

// toneSettingKey is the guild_settings key holding a guild's free-text tone.
// It reuses the existing generic per-guild settings table (no schema change).
const toneSettingKey = "tone"

// maxToneRunes bounds the stored tone so a prompt cannot be flooded.
const maxToneRunes = 200

// toneDBDeadline bounds a single /tone database read or write so the command
// cannot exceed Discord's interaction deadline under SQLite contention. The
// underlying call may still be in flight when the deadline elapses.
const toneDBDeadline = 1500 * time.Millisecond

// toneFor reads a guild's configured tone, or "" when unset or the database is
// unavailable. It never panics on a missing database.
func (manager *Manager) toneFor(guildID string) string {
	tone, _ := manager.readTone(guildID)
	return tone
}

// readTone reads the guild tone, distinguishing a read error from absence.
func (manager *Manager) readTone(guildID string) (string, error) {
	if guildID == "" {
		return "", nil
	}
	db := manager.getDB()
	if db == nil {
		return "", nil
	}
	tone, err := db.GetGuildSetting(guildID, toneSettingKey)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(tone), nil
}

// toneResolver returns a memoized, lazy tone resolver for a guild. It performs
// at most one database read, and only when a prompt is actually built, so
// commands that never generate text (e.g. /ping) do no tone lookup.
func (manager *Manager) toneResolver(guildID string) func() string {
	var once sync.Once
	var tone string
	return func() string {
		once.Do(func() {
			if manager.toneLookup != nil {
				tone = manager.toneLookup(guildID)
				return
			}
			tone, _ = manager.readTone(guildID)
		})
		return tone
	}
}

// handleTone sets, clears, or reports the guild's free-text tone for
// Gemini-generated interaction replies. It is separate from /announce (which
// controls the spoken TTS voice) and only affects the AI reply text.
//
// Any member who can invoke /tone may change it, matching the original #3
// behaviour; there is no admin gate.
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
		tone, err, ok := manager.readToneBounded(interaction.GuildID)
		if !ok {
			return ephemeralReply("The database is busy right now. Try again in a moment.")
		}
		if err != nil {
			return ephemeralReply("Couldn't read the tone right now.")
		}
		if tone == "" {
			return ephemeralReply("No tone set. Use /tone tone:<text> to set one.")
		}
		return ephemeralReply("Current tone: " + tone)
	}

	tone := strings.TrimSpace(raw)
	if len([]rune(tone)) > maxToneRunes {
		return ephemeralReply(fmt.Sprintf("Tone is too long (%d characters max).", maxToneRunes))
	}

	err, ok := manager.writeToneBounded(interaction.GuildID, tone)
	if !ok {
		return ephemeralReply("The database is busy right now. Try again in a moment.")
	}
	if err != nil {
		log.Errorf("failed to save guild tone: %v", err)
		return ephemeralReply("Couldn't save the tone. Try again.")
	}
	if tone == "" {
		return ephemeralReply("Tone cleared. Replies use the default personality.")
	}
	return ephemeralReply("Tone set: " + tone)
}

// readToneBounded runs readTone with a deadline. ok is false when the deadline
// elapsed (the read is abandoned; the database may still be busy).
func (manager *Manager) readToneBounded(guildID string) (tone string, err error, ok bool) {
	type result struct {
		tone string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		t, e := manager.readTone(guildID)
		ch <- result{t, e}
	}()
	select {
	case r := <-ch:
		return r.tone, r.err, true
	case <-time.After(toneDBDeadline):
		return "", nil, false
	}
}

// writeToneBounded runs the write with a deadline. ok is false when the deadline
// elapsed; the write may still complete in the background.
func (manager *Manager) writeToneBounded(guildID, tone string) (err error, ok bool) {
	db := manager.getDB()
	if db == nil {
		return nil, true
	}
	ch := make(chan error, 1)
	go func() {
		ch <- db.SetGuildSetting(guildID, toneSettingKey, tone)
	}()
	select {
	case e := <-ch:
		return e, true
	case <-time.After(toneDBDeadline):
		return nil, false
	}
}
