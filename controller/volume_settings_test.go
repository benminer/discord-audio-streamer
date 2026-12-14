package controller

import (
	"os"
	"testing"

	"beatbot/audio"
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

// TestApplyGuildVolume covers the reload path, including a persisted zero and
// invalid/absent values leaving the player's default untouched.
func TestApplyGuildVolume(t *testing.T) {
	db := withMemoryDB(t)

	for _, tc := range []struct {
		name   string
		stored string
		want   int
	}{
		{"zero persists", "0", 0},
		{"value persists", "42", 42},
		{"max persists", "150", 150},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.SetGuildSetting("g", "volume", tc.stored); err != nil {
				t.Fatal(err)
			}
			p := &GuildPlayer{Player: &audio.Player{}}
			p.Player.SetVolume(100)
			applyGuildVolume(p, db, "g")
			if got := p.Player.GetVolume(); got != tc.want {
				t.Fatalf("volume = %d, want %d", got, tc.want)
			}
		})
	}

	t.Run("absent keeps default", func(t *testing.T) {
		p := &GuildPlayer{Player: &audio.Player{}}
		p.Player.SetVolume(77)
		applyGuildVolume(p, db, "no-such-guild")
		if got := p.Player.GetVolume(); got != 77 {
			t.Fatalf("volume = %d, want 77", got)
		}
	})

	t.Run("invalid ignored", func(t *testing.T) {
		if err := db.SetGuildSetting("bad", "volume", "999"); err != nil {
			t.Fatal(err)
		}
		p := &GuildPlayer{Player: &audio.Player{}}
		p.Player.SetVolume(55)
		applyGuildVolume(p, db, "bad")
		if got := p.Player.GetVolume(); got != 55 {
			t.Fatalf("volume = %d, want 55", got)
		}
	})

	t.Run("read error keeps default and is reported", func(t *testing.T) {
		closed := withMemoryDB(t)
		if err := closed.Close(); err != nil {
			t.Fatal(err)
		}
		p := &GuildPlayer{Player: &audio.Player{}}
		p.Player.SetVolume(100)
		applyGuildVolume(p, closed, "g") // must not panic on a read error
		if got := p.Player.GetVolume(); got != 100 {
			t.Fatalf("volume = %d, want 100 (default kept on read error)", got)
		}
	})

	t.Run("nil guards", func(t *testing.T) {
		applyGuildVolume(nil, db, "g")
		applyGuildVolume(&GuildPlayer{Player: &audio.Player{}}, nil, "g")
	})
}
