package handlers

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"beatbot/controller"
	"beatbot/database"

	_ "modernc.org/sqlite"
)

// toneCommand drives the real /tone route (deferred) and returns the initial
// acknowledgement plus the follow-up payload.
func toneCommand(t *testing.T, f *testFixture, options ...InteractionOption) (Response, string) {
	t.Helper()
	resp := f.manager.HandleInteraction(&Interaction{
		Type:    2,
		GuildID: "guild-tone",
		Token:   "tok",
		Data:    InteractionData{Name: "tone", Options: options},
	})
	return resp, f.waitPayload(2 * time.Second)
}

func TestHandleToneSetsReadsAndClears(t *testing.T) {
	f := newTestFixture()
	t.Cleanup(func() { _ = f.db.Close() })

	// Set a tone: deferred ack, then a confirmed follow-up.
	resp, payload := toneCommand(t, f, InteractionOption{Name: "tone", Value: "dry and understated"})
	if resp.Type != 5 || resp.Data.Flags != 64 {
		t.Fatalf("set ack = %+v, want ephemeral Type 5", resp)
	}
	if !strings.Contains(payload, "Tone set: dry and understated") {
		t.Fatalf("set followup = %q", payload)
	}
	if got := f.manager.toneFor("guild-tone"); got != "dry and understated" {
		t.Fatalf("toneFor after set = %q", got)
	}

	// View the tone (no option).
	resp, payload = toneCommand(t, f)
	if resp.Type != 5 {
		t.Fatalf("view ack type = %d, want 5", resp.Type)
	}
	if !strings.Contains(payload, "Current tone: dry and understated") {
		t.Fatalf("view followup = %q", payload)
	}

	// Clear the tone (whitespace-only option).
	_, payload = toneCommand(t, f, InteractionOption{Name: "tone", Value: "   "})
	if !strings.Contains(payload, "Tone cleared") {
		t.Fatalf("clear followup = %q", payload)
	}
	if got := f.manager.toneFor("guild-tone"); got != "" {
		t.Fatalf("toneFor after clear = %q, want empty", got)
	}
}

func TestHandleToneRejectsTooLong(t *testing.T) {
	f := newTestFixture()
	t.Cleanup(func() { _ = f.db.Close() })
	long := strings.Repeat("x", maxToneRunes+1)

	_, payload := toneCommand(t, f, InteractionOption{Name: "tone", Value: long})
	if !strings.Contains(payload, "too long") {
		t.Fatalf("long-tone followup = %q", payload)
	}
	if got := f.manager.toneFor("guild-tone"); got != "" {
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

// TestPingSkipsPlayerInitialization proves a cold guild /ping (guild and channel
// set) does not initialize the guild player, which reads guild settings and can
// block on database contention.
func TestPingSkipsPlayerInitialization(t *testing.T) {
	calls := 0
	m := &Manager{
		Hints: NewHints(),
		playerLookup: func(string) *controller.GuildPlayer {
			calls++
			return nil
		},
	}

	resp := m.HandleInteraction(&Interaction{
		Type:      2,
		GuildID:   "guild-1",
		ChannelID: "chan-1",
		Data:      InteractionData{Name: "ping"},
	})
	if resp.Type != 4 {
		t.Fatalf("ping response type = %d, want 4", resp.Type)
	}
	if calls != 0 {
		t.Fatalf("ping initialized the player %d times, want 0", calls)
	}
}

func TestToneResolverMemoizes(t *testing.T) {
	calls := 0
	m := &Manager{toneLookup: func(string) string { calls++; return "dry" }}

	resolve := m.toneResolver("guild-memo")
	if got := resolve(context.Background()); got != "dry" {
		t.Fatalf("resolve() = %q, want dry", got)
	}
	if got := resolve(context.Background()); got != "dry" {
		t.Fatalf("resolve() second = %q, want dry", got)
	}
	if calls != 1 {
		t.Fatalf("toneLookup calls = %d, want 1 (memoized)", calls)
	}
}

// TestToneReadHonorsCancelledContext proves the tone read is cancellable: a
// canceled context returns an error instead of blocking on the database.
func TestToneReadHonorsCancelledContext(t *testing.T) {
	f := newTestFixture()
	t.Cleanup(func() { _ = f.db.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.manager.readTone(ctx, "guild-x"); err == nil {
		t.Fatal("expected an error for a canceled context, got nil")
	}
}

// TestToneDeferredAckSurvivesContention is a real SQLite contention test: a
// second connection holds the write lock while /tone is dispatched. The
// acknowledgement must return immediately (it no longer touches the database
// before responding), and the deferred worker must commit and deliver the
// confirmed result once the lock is released — no retry-then-late-commit.
func TestToneDeferredAckSurvivesContention(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tone-contention.db")
	old := os.Getenv("DB_PATH")
	if err := os.Setenv("DB_PATH", path); err != nil {
		t.Fatalf("setenv: %v", err)
	}
	t.Cleanup(func() { _ = os.Setenv("DB_PATH", old) })

	db, err := database.New()
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// Hold the SQLite write lock from a second connection.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	tx, err := raw.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO guild_settings(guild_id, key, value) VALUES('lock','lock','1')`); err != nil {
		t.Fatalf("acquire write lock: %v", err)
	}

	payloads := make(chan string, 4)
	m := &Manager{
		Hints:          NewHints(),
		dbLookup:       func() *database.Database { return db },
		followupClient: &http.Client{Transport: &capturingTransport{payloads: payloads, onSend: func(string) {}}},
	}

	start := time.Now()
	resp := m.HandleInteraction(&Interaction{
		Type:    2,
		GuildID: "guild-contended",
		Token:   "tok",
		Data:    InteractionData{Name: "tone", Options: []InteractionOption{{Name: "tone", Value: "cool"}}},
	})
	elapsed := time.Since(start)
	if resp.Type != 5 {
		t.Fatalf("ack type = %d, want 5 (deferred)", resp.Type)
	}
	if elapsed > time.Second {
		t.Fatalf("ack took %s under a held write lock, want immediate", elapsed)
	}

	// Release the write lock; the deferred worker's write then commits and the
	// confirmed follow-up arrives.
	if err := tx.Rollback(); err != nil {
		t.Fatalf("release write lock: %v", err)
	}

	select {
	case payload := <-payloads:
		if !strings.Contains(payload, "Tone set: cool") {
			t.Fatalf("follow-up = %q, want the confirmed set result", payload)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("no confirmed follow-up after the write lock was released")
	}

	if got, _ := db.GetGuildSetting("guild-contended", "tone"); got != "cool" {
		t.Fatalf("stored tone = %q, want cool", got)
	}
}
