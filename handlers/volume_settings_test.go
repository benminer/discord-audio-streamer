package handlers

import (
	"context"
	"os"
	"strings"
	"testing"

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

// TestHandleVolumeValidationAndDBUnavailable covers the explicit error replies:
// out-of-range input, and an unavailable database (a zero-value controller).
func TestHandleVolumeValidationAndDBUnavailable(t *testing.T) {
	manager := &Manager{Controller: &controller.Controller{}}

	volumeInteraction := func(value string) *Interaction {
		return &Interaction{
			GuildID: "g",
			Data:    InteractionData{Name: "volume", Options: []InteractionOption{{Name: "volume", Value: value}}},
		}
	}

	resp := manager.handleVolume(context.Background(), volumeInteraction("151"))
	if resp.Type != 4 || !strings.Contains(resp.Data.Content, "between 0 and 150") {
		t.Fatalf("out-of-range response = %+v, want a range error", resp)
	}

	resp = manager.handleVolume(context.Background(), volumeInteraction("0"))
	if resp.Type != 4 || !strings.Contains(resp.Data.Content, "Database is not available") {
		t.Fatalf("db-unavailable response = %+v, want a database error", resp)
	}
}
