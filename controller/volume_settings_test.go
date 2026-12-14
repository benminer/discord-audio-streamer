package controller

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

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

	t.Run("read error mutes until reload succeeds", func(t *testing.T) {
		closed := withMemoryDB(t)
		if err := closed.Close(); err != nil {
			t.Fatal(err)
		}
		p := &GuildPlayer{Player: &audio.Player{}}
		p.Player.SetVolume(100)
		applyGuildVolume(p, closed, "g") // must not panic on a read error
		if got := p.Player.GetVolume(); got != 0 {
			t.Fatalf("volume = %d, want 0 (safe mute until the read succeeds)", got)
		}
	})

	t.Run("nil guards", func(t *testing.T) {
		applyGuildVolume(nil, db, "g")
		applyGuildVolume(&GuildPlayer{Player: &audio.Player{}}, nil, "g")
	})
}

// TestRetryApplyGuildVolumeRespectsNewerCommand reproduces the late-reload race:
// a read that failed, a newer /volume command committing 80, then the reload
// reading 0 must not overwrite the newer command.
func TestRetryApplyGuildVolumeRespectsNewerCommand(t *testing.T) {
	db := withMemoryDB(t)
	if err := db.SetGuildSetting("g", "volume", "0"); err != nil {
		t.Fatal(err)
	}
	p := &GuildPlayer{Player: &audio.Player{}}
	p.Player.SetVolume(80) // a newer /volume already applied 80

	release, baseline := p.LockGuildVolume()
	release()
	p.BumpVolumeRevision() // the newer command

	retryApplyGuildVolume(p, db, "g", baseline, time.Now().Add(5*time.Second)) // reads 0, but was superseded
	if got := p.Player.GetVolume(); got != 80 {
		t.Fatalf("volume = %d, want 80 (a late reload must not overwrite a newer command)", got)
	}
}

// TestRetryApplyGuildVolumeAppliesWhenNotSuperseded asserts the reload applies
// the stored value when no /volume command intervened.
func TestRetryApplyGuildVolumeAppliesWhenNotSuperseded(t *testing.T) {
	db := withMemoryDB(t)
	if err := db.SetGuildSetting("g2", "volume", "0"); err != nil {
		t.Fatal(err)
	}
	p := &GuildPlayer{Player: &audio.Player{}}
	p.Player.SetVolume(100)

	release, baseline := p.LockGuildVolume()
	release()

	retryApplyGuildVolume(p, db, "g2", baseline, time.Now().Add(5*time.Second))
	if got := p.Player.GetVolume(); got != 0 {
		t.Fatalf("volume = %d, want 0 (reload applied)", got)
	}
}

// TestApplyGuildVolumeValueLockedDeadline covers the linearization check: an
// expired deadline must not publish, and a live deadline publishes.
func TestApplyGuildVolumeValueLockedDeadline(t *testing.T) {
	t.Run("expired does not publish", func(t *testing.T) {
		p := &GuildPlayer{Player: &audio.Player{}}
		p.Player.SetVolume(100)
		release, baseline := p.LockGuildVolume()
		release()

		// A value with many leading zeros parses slowly; the deadline is past, so
		// nothing may be published.
		val := strings.Repeat("0", 2000) + "65"
		if applyGuildVolumeValueLocked(p, val, baseline, time.Now().Add(-time.Millisecond), false) {
			t.Fatal("published with an expired deadline")
		}
		if got := p.Player.GetVolume(); got != 100 {
			t.Fatalf("volume = %d, want 100 (expired deadline must not publish)", got)
		}
	})

	t.Run("live publishes", func(t *testing.T) {
		p := &GuildPlayer{Player: &audio.Player{}}
		p.Player.SetVolume(100)
		release, baseline := p.LockGuildVolume()
		release()

		if !applyGuildVolumeValueLocked(p, "65", baseline, time.Now().Add(time.Second), false) {
			t.Fatal("did not publish within the deadline")
		}
		if got := p.Player.GetVolume(); got != 65 {
			t.Fatalf("volume = %d, want 65", got)
		}
	})

	t.Run("superseded does not overwrite", func(t *testing.T) {
		p := &GuildPlayer{Player: &audio.Player{}}
		p.Player.SetVolume(80)
		release, baseline := p.LockGuildVolume()
		release()
		p.BumpVolumeRevision() // a newer /volume command

		if !applyGuildVolumeValueLocked(p, "65", baseline, time.Now().Add(time.Second), false) {
			t.Fatal("expected the deadline check to pass")
		}
		if got := p.Player.GetVolume(); got != 80 {
			t.Fatalf("volume = %d, want 80 (superseded reload must not overwrite)", got)
		}
	})
}

// TestApplyGuildVolumeInitialExpiryMutes asserts that when the cold read
// succeeds but the initial publication misses the budget (lock contention), the
// player is muted rather than left at the louder creation default, and the retry
// then publishes the saved value once the lock is free.
func TestApplyGuildVolumeInitialExpiryMutes(t *testing.T) {
	db := withMemoryDB(t)
	if err := db.SetGuildSetting("g", "volume", "65"); err != nil {
		t.Fatal(err)
	}

	// Shorten the budget and make the initial publication consume past it, so the
	// retry's deadline can be checked for freshness against an expired initial one.
	prevDeadline := volumeReloadDeadline
	volumeReloadDeadline = 50 * time.Millisecond
	t.Cleanup(func() { volumeReloadDeadline = prevDeadline })

	prevVal := applyGuildVolumeValueFn
	applyGuildVolumeValueFn = func(*GuildPlayer, string, uint64, time.Time, bool) bool {
		time.Sleep(60 * time.Millisecond) // let the initial deadline lapse
		return false
	}
	t.Cleanup(func() { applyGuildVolumeValueFn = prevVal })

	// Capture the retry (its inputs and deadline) instead of running it, so the
	// test is deterministic and leaves no background goroutine.
	type retryCall struct {
		guildID  string
		baseline uint64
		deadline time.Time
	}
	var call retryCall
	retried := make(chan struct{}, 1)
	prevRetry := applyGuildVolumeRetry
	applyGuildVolumeRetry = func(_ *GuildPlayer, _ *database.Database, guildID string, baseline uint64, deadline time.Time) {
		call = retryCall{guildID, baseline, deadline}
		select {
		case retried <- struct{}{}:
		default:
		}
	}
	t.Cleanup(func() { applyGuildVolumeRetry = prevRetry })

	p := &GuildPlayer{Player: &audio.Player{}}
	p.Player.SetVolume(100) // creation default

	applyGuildVolume(p, db, "g")

	// The read succeeded but publication missed the budget: the player must be
	// muted, not left at the louder creation default.
	if got := p.Player.GetVolume(); got != 0 {
		t.Fatalf("volume = %d, want 0 (safe mute on initial publication expiry)", got)
	}
	select {
	case <-retried:
	case <-time.After(time.Second):
		t.Fatal("initial publication expiry did not start a retry")
	}
	if call.guildID != "g" {
		t.Fatalf("retry guildID = %q, want %q", call.guildID, "g")
	}
	// The retry must start a FRESH window (an expired-deadline mutant survives
	// otherwise).
	if !call.deadline.After(time.Now()) {
		t.Fatalf("retry deadline %v is not in the future (fresh window)", call.deadline)
	}
}

// TestRetryApplyGuildVolumeRecoversSavedValue asserts the retry publishes the
// saved value once the read succeeds, for a saved zero and a positive value.
func TestRetryApplyGuildVolumeRecoversSavedValue(t *testing.T) {
	db := withMemoryDB(t)
	for _, tc := range []struct {
		name   string
		stored string
		want   int
	}{
		{"saved zero", "0", 0},
		{"saved positive", "65", 65},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.SetGuildSetting("g", "volume", tc.stored); err != nil {
				t.Fatal(err)
			}
			p := &GuildPlayer{Player: &audio.Player{}}
			p.Player.SetVolume(0) // temporary safe mute
			release, baseline := p.LockGuildVolume()
			release()

			retryApplyGuildVolume(p, db, "g", baseline, time.Now().Add(time.Second))
			if got := p.Player.GetVolume(); got != tc.want {
				t.Fatalf("volume = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestParseGuildVolumeBoundaries covers the decode boundaries, including a long
// leading-zero value.
func TestParseGuildVolumeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
		ok   bool
	}{
		{"", 0, false},
		{"0", 0, true},
		{"150", 150, true},
		{"151", 0, false},
		{"-1", 0, false},
		{"abc", 0, false},
		{strings.Repeat("0", 30) + "65", 65, true},
	} {
		got, ok := parseGuildVolume(tc.in)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Fatalf("parseGuildVolume(%q) = (%d,%v), want (%d,%v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// TestApplyGuildVolumeValueLockedUnderLockDeadline covers the under-lock recheck:
// while the lock is held, nothing publishes and the call returns false once the
// deadline passes.
func TestApplyGuildVolumeValueLockedUnderLockDeadline(t *testing.T) {
	p := &GuildPlayer{Player: &audio.Player{}}
	p.Player.SetVolume(100)
	release, baseline := p.LockGuildVolume()
	defer release()

	if applyGuildVolumeValueLocked(p, "65", baseline, time.Now().Add(20*time.Millisecond), false) {
		t.Fatal("published while the lock was held")
	}
	if got := p.Player.GetVolume(); got != 100 {
		t.Fatalf("volume = %d, want 100 (nothing published while the lock was held)", got)
	}
}

// TestRetryApplyGuildVolumeIndependentOfPlaybackReset asserts the reload is not
// cancelled by a playback Reset (a cancelled player context) and still applies
// the saved volume, so the player is not left permanently muted.
func TestRetryApplyGuildVolumeIndependentOfPlaybackReset(t *testing.T) {
	db := withMemoryDB(t)
	if err := db.SetGuildSetting("g", "volume", "30"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // simulate a playback Reset having cancelled the player context
	p := &GuildPlayer{Player: &audio.Player{}, playerCtx: ctx}
	p.Player.SetVolume(0) // temporary safe mute

	release, baseline := p.LockGuildVolume()
	release()

	retryApplyGuildVolume(p, db, "g", baseline, time.Now().Add(5*time.Second))
	if got := p.Player.GetVolume(); got != 30 {
		t.Fatalf("volume = %d, want 30 (reload must survive playback Reset)", got)
	}
}

// TestRetryApplyGuildVolumeNoRaceWithPlaybackReset replaces the player context
// concurrently with the retry; the retry must not read it (validated by -race).
func TestRetryApplyGuildVolumeNoRaceWithPlaybackReset(t *testing.T) {
	db := withMemoryDB(t)
	if err := db.SetGuildSetting("g", "volume", "30"); err != nil {
		t.Fatal(err)
	}
	p := &GuildPlayer{Player: &audio.Player{}}
	release, baseline := p.LockGuildVolume()
	release()

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			ctx, cancel := context.WithCancel(context.Background())
			p.playerCtx = ctx // simulate Reset replacing the context
			cancel()
		}
	}()

	retryApplyGuildVolume(p, db, "g", baseline, time.Now().Add(5*time.Second))
	close(stop)
	<-done // join the context-swap goroutine
}

// TestRetryApplyGuildVolumeRestoresDefaultOnMissingOrInvalid asserts a
// successful retry that finds no (or an invalid) setting restores the default
// instead of permanently keeping the temporary safe mute.
func TestRetryApplyGuildVolumeRestoresDefaultOnMissingOrInvalid(t *testing.T) {
	db := withMemoryDB(t)
	if err := db.SetGuildSetting("bad", "volume", "999"); err != nil {
		t.Fatal(err)
	}

	for _, guildID := range []string{"missing-guild", "bad"} {
		t.Run(guildID, func(t *testing.T) {
			p := &GuildPlayer{Player: &audio.Player{}}
			p.Player.SetVolume(0) // temporary safe mute after a read error

			release, baseline := p.LockGuildVolume()
			release()

			retryApplyGuildVolume(p, db, guildID, baseline, time.Now().Add(5*time.Second))
			if got := p.Player.GetVolume(); got != 100 {
				t.Fatalf("volume = %d, want 100 (default restored)", got)
			}
		})
	}
}
