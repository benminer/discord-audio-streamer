package handlers

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
// never generates text performs no tone lookup.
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

// openContendedDB creates a file-backed database and holds its write lock from a
// second connection, representing an occupied SQLite pool. The returned release
// function is safe to call more than once and is also registered as cleanup.
func openContendedDB(t *testing.T, name string) (db *database.Database, release func()) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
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

	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback() }) }
	t.Cleanup(release)
	return db, release
}

// TestPingSkipsPlayerInitUnderContention is mutation-sensitive: with a non-nil
// database the pre-dispatch block would call getPlayer unless the
// interactionNeedsPlayer gate skips /ping, so the counting playerLookup fails the
// test if the gate is removed. The write lock is held throughout, so a player
// lookup would also have to wait on the occupied pool.
func TestPingSkipsPlayerInitUnderContention(t *testing.T) {
	db, _ := openContendedDB(t, "ping-contention.db")

	lookups := 0
	m := &Manager{
		Hints:        NewHints(),
		dbLookup:     func() *database.Database { return db },
		playerLookup: func(string) *controller.GuildPlayer { lookups++; return nil },
	}

	start := time.Now()
	resp := m.HandleInteraction(&Interaction{
		Type:      2,
		GuildID:   "guild-1",
		ChannelID: "chan-1",
		Data:      InteractionData{Name: "ping"},
	})
	if resp.Type != 4 {
		t.Fatalf("ping response type = %d, want 4", resp.Type)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("ping took %s under an occupied pool, want immediate", elapsed)
	}
	if lookups != 0 {
		t.Fatalf("ping performed %d player lookups, want 0", lookups)
	}
}

// TestToneSkipsPlayerInit mirrors the ping case for /tone: it must acknowledge
// without initializing the guild player.
func TestToneSkipsPlayerInit(t *testing.T) {
	f := newTestFixture()
	t.Cleanup(func() { _ = f.db.Close() })

	lookups := 0
	m := &Manager{
		Hints:          NewHints(),
		dbLookup:       func() *database.Database { return f.db },
		playerLookup:   func(string) *controller.GuildPlayer { lookups++; return nil },
		followupClient: f.manager.followupClient,
	}

	resp := m.HandleInteraction(&Interaction{
		Type:      2,
		GuildID:   "guild-1",
		ChannelID: "chan-1",
		Token:     "tok",
		Data:      InteractionData{Name: "tone", Options: []InteractionOption{{Name: "tone", Value: "cool"}}},
	})

	// Drain the deferred worker's terminal follow-up BEFORE any fatal assertion,
	// so the spawned worker's database work completes before t.Cleanup closes the
	// database. This is DB-work completion, not a goroutine join.
	payload := f.waitPayload(2 * time.Second)

	if resp.Type != 5 {
		t.Fatalf("tone ack type = %d, want 5 (deferred)", resp.Type)
	}
	if !strings.Contains(payload, "Tone set: cool") {
		t.Fatalf("follow-up = %q", payload)
	}
	if lookups != 0 {
		t.Fatalf("tone performed %d player lookups, want 0", lookups)
	}
}

// TestToneDeferredAckSurvivesContention is a deterministic SQLite contention test:
// a second connection holds the write lock, so the deferred worker blocks inside
// its write. The test waits (via the toneWriter seam) until the worker has
// entered the write, asserts the ack was already immediate and no follow-up has
// arrived, then releases the lock and asserts the confirmed follow-up and the
// committed value. No retry-then-late-commit is possible.
func TestToneDeferredAckSurvivesContention(t *testing.T) {
	db, release := openContendedDB(t, "tone-contention.db")

	payloads := make(chan string, 4)
	entered := make(chan struct{})
	var enteredOnce sync.Once
	m := &Manager{
		Hints:    NewHints(),
		dbLookup: func() *database.Database { return db },
		toneWriter: func(guildID, value string) error {
			enteredOnce.Do(func() { close(entered) })
			return db.SetGuildSetting(guildID, toneSettingKey, value) // blocks on the held write lock
		},
		followupClient: &http.Client{Transport: &capturingTransport{payloads: payloads, onSend: func(string) {}}},
	}

	start := time.Now()
	resp := m.HandleInteraction(&Interaction{
		Type:    2,
		GuildID: "guild-contended",
		Token:   "tok",
		Data:    InteractionData{Name: "tone", Options: []InteractionOption{{Name: "tone", Value: "cool"}}},
	})
	if resp.Type != 5 {
		t.Fatalf("ack type = %d, want 5 (deferred)", resp.Type)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("ack took %s under a held write lock, want immediate", elapsed)
	}

	// The deferred worker must have entered the write and be blocked on the lock.
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("deferred tone worker never entered the write")
	}

	// No follow-up can arrive while the write is blocked.
	select {
	case payload := <-payloads:
		t.Fatalf("follow-up arrived before the lock was released: %q", payload)
	default:
	}

	release()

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
