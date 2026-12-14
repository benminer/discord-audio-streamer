package handlers

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	sentry "github.com/getsentry/sentry-go"

	"beatbot/controller"
	"beatbot/database"
)

func withMemoryDB(t *testing.T) *database.Database {
	t.Helper()
	old, had := os.LookupEnv("DB_PATH")
	if err := os.Setenv("DB_PATH", ":memory:"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			os.Setenv("DB_PATH", old)
		} else {
			os.Unsetenv("DB_PATH")
		}
	})
	db, err := database.New()
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestSetGuildVolumePersistsZero asserts the persistence helper stores zero as
// the literal "0" and round-trips other values.
func TestSetGuildVolumePersistsZero(t *testing.T) {
	db := withMemoryDB(t)

	if err := setGuildVolume(db, "g", 0); err != nil {
		t.Fatal(err)
	}
	if got, err := db.GetGuildSetting("g", "volume"); err != nil || got != "0" {
		t.Fatalf("stored volume = %q (err %v), want \"0\"", got, err)
	}

	if err := setGuildVolume(db, "g", 150); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetGuildSetting("g", "volume"); got != "150" {
		t.Fatalf("stored volume = %q, want \"150\"", got)
	}
}

// TestSetGuildVolumeReportsError asserts a write failure is surfaced (a closed
// database), so the handler can avoid claiming success.
func TestSetGuildVolumeReportsError(t *testing.T) {
	db := withMemoryDB(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := setGuildVolume(db, "g", 30); err == nil {
		t.Fatal("expected an error writing to a closed database")
	}
}

// TestNormalizeVolume asserts the preserved 0..150 clamp behavior.
func TestNormalizeVolume(t *testing.T) {
	for _, tc := range []struct{ in, want int }{
		{-5, 0}, {0, 0}, {75, 75}, {150, 150}, {200, 150},
	} {
		if got := normalizeVolume(tc.in); got != tc.want {
			t.Fatalf("normalizeVolume(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// TestGuildVolumeLockSerializes asserts the per-guild volume lock excludes
// concurrent holders, so the durable write and live apply for a guild cannot
// interleave with another /volume.
func TestGuildVolumeLockSerializes(t *testing.T) {
	lock := guildVolumeLock("serialize-guild")
	lock.Lock()

	acquired := make(chan struct{})
	go func() {
		l := guildVolumeLock("serialize-guild")
		l.Lock()
		close(acquired)
		l.Unlock()
	}()

	select {
	case <-acquired:
		t.Fatal("guild volume lock was acquired while already held")
	case <-time.After(50 * time.Millisecond):
	}

	lock.Unlock()
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("guild volume lock was not acquired after release")
	}
}

// TestHandleVolumeValidationAndDBUnavailable covers the preserved invalid-input
// reply and the explicit persistence error when the database is unavailable
// (a zero-value controller). handleVolume is the deferred worker; calling it
// directly runs it deterministically.
func TestHandleVolumeValidationAndDBUnavailable(t *testing.T) {
	manager := &Manager{Controller: &controller.Controller{}}

	var mu sync.Mutex
	var sends []string
	manager.followupSender = func(url string, payload []byte) error {
		mu.Lock()
		sends = append(sends, string(payload))
		mu.Unlock()
		return nil
	}

	volumeInteraction := func(value string) *Interaction {
		return &Interaction{
			GuildID: "g",
			Member:  MemberData{User: UserData{ID: "u", Username: "tester"}},
			Data:    InteractionData{Name: "volume", Options: []InteractionOption{{Name: "volume", Value: value}}},
		}
	}
	run := func(value string) {
		span := sentry.StartTransaction(context.Background(), "test")
		manager.handleVolume(context.Background(), span, volumeInteraction(value))
	}

	run("loud")
	run("0")

	mu.Lock()
	joined := strings.Join(sends, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "Invalid volume") {
		t.Fatalf("missing the preserved \"Invalid volume\" reply in %v", sends)
	}
	if !strings.Contains(joined, "Database is not available") {
		t.Fatalf("missing the database-unavailable reply in %v", sends)
	}
}
