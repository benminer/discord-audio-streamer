package handlers

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sentry "github.com/getsentry/sentry-go"

	"beatbot/audio"
	"beatbot/config"
	"beatbot/controller"
	"beatbot/database"
)

// disableGemini turns Gemini off for the test and restores the previous global
// value on cleanup, so a worker that reads config cannot leak a changed value.
func disableGemini(t *testing.T) {
	t.Helper()
	prev := config.Config.Gemini.Enabled
	config.Config.Gemini.Enabled = false
	t.Cleanup(func() { config.Config.Gemini.Enabled = prev })
}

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
	player := &controller.GuildPlayer{Player: &audio.Player{}}
	release, _ := player.LockGuildVolume()

	acquired := make(chan struct{})
	go func() {
		rel, _ := player.LockGuildVolume()
		close(acquired)
		rel()
	}()

	select {
	case <-acquired:
		t.Fatal("guild volume lock was acquired while already held")
	case <-time.After(50 * time.Millisecond):
	}

	release()
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("guild volume lock was not acquired after release")
	}
}

// TestVolumeConcurrentCommandsStayConsistent runs two real handleVolume calls
// with a write barrier and asserts the stored and live volumes end equal (the
// per-guild lock serializes resolve -> write -> apply).
func TestVolumeConcurrentCommandsStayConsistent(t *testing.T) {
	disableGemini(t) // keep the workers' DJ replies fast

	db := withMemoryDB(t)
	player := &controller.GuildPlayer{Player: &audio.Player{}}
	manager := &Manager{
		Hints:          NewHints(),
		dbLookup:       func() *database.Database { return db },
		playerLookup:   func(string) *controller.GuildPlayer { return player },
		followupSender: func(string, []byte) error { return nil },
	}

	firstEntered := make(chan struct{})
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	defer release() // unconditional cleanup so an early failure cannot hang workers

	var wg sync.WaitGroup
	// Join every worker before the DB is closed, even on an early failure (this
	// cleanup runs before withMemoryDB's Close because it is registered later).
	t.Cleanup(func() {
		release()
		joined := make(chan struct{})
		go func() { wg.Wait(); close(joined) }()
		select {
		case <-joined:
		case <-time.After(2 * time.Second):
		}
	})

	var calls int32
	manager.writeGuildVolume = func(d *database.Database, guildID string, volume int) error {
		if atomic.AddInt32(&calls, 1) == 1 {
			close(firstEntered)
			<-releaseCh
		}
		return d.SetGuildSetting(guildID, "volume", strconv.Itoa(volume))
	}

	run := func(value string) {
		span := sentry.StartTransaction(context.Background(), "test")
		manager.handleVolume(context.Background(), span, &Interaction{
			GuildID: "g",
			Member:  MemberData{User: UserData{ID: "u", Username: "t"}},
			Data:    InteractionData{Name: "volume", Options: []InteractionOption{{Name: "volume", Value: value}}},
		})
	}

	wg.Add(1)
	go func() { defer wg.Done(); run("20") }()
	select {
	case <-firstEntered: // first holds the lock, blocked inside its write
	case <-time.After(2 * time.Second):
		t.Fatal("the first /volume never reached its write")
	}

	secondDone := make(chan struct{})
	wg.Add(1)
	go func() { defer wg.Done(); run("80"); close(secondDone) }()
	select {
	case <-secondDone:
		t.Fatal("the second /volume completed while the per-guild lock was held")
	case <-time.After(100 * time.Millisecond):
	}

	release()
	joined := make(chan struct{})
	go func() { wg.Wait(); close(joined) }()
	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("a /volume worker did not finish after release")
	}

	stored, err := db.GetGuildSetting("g", "volume")
	if err != nil {
		t.Fatal(err)
	}
	if live := strconv.Itoa(player.Player.GetVolume()); stored != live {
		t.Fatalf("stored volume %q != live volume %q", stored, live)
	}
}

// TestHandleVolumeDefersBeforeSharedInit asserts a guild-shaped /volume returns
// the deferred Type 5 acknowledgement without running the shared player
// resolution (which would block on a cold GetPlayer). The player lookup blocks,
// so if /volume were routed through the shared init the acknowledgement could
// not arrive; the worker is released afterwards.
func TestHandleVolumeDefersBeforeSharedInit(t *testing.T) {
	// Keep the worker's DJ reply deterministic and fast so it finishes within the
	// test (restored on cleanup).
	disableGemini(t)

	db := withMemoryDB(t)
	block := make(chan struct{})
	var mu sync.Mutex
	sends := 0
	manager := &Manager{
		Hints:    NewHints(),
		dbLookup: func() *database.Database { return db },
		playerLookup: func(string) *controller.GuildPlayer {
			<-block // block any player resolution: shared init or worker
			return &controller.GuildPlayer{Player: &audio.Player{}}
		},
		followupSender: func(string, []byte) error {
			mu.Lock()
			sends++
			mu.Unlock()
			return nil
		},
	}

	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(block) }) }
	defer release() // unconditional: never leave the dispatch worker blocked

	// Drain the worker before the DB is closed: this cleanup is registered after
	// withMemoryDB's Close, so it runs first even when the test fails.
	t.Cleanup(func() {
		release()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := sends
			mu.Unlock()
			if n > 0 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})

	done := make(chan Response, 1)
	go func() {
		done <- manager.HandleInteraction(&Interaction{
			Type:      2,
			GuildID:   "g",
			ChannelID: "c",
			Member:    MemberData{User: UserData{ID: "u", Username: "t"}},
			Data:      InteractionData{Name: "volume", Options: []InteractionOption{{Name: "volume", Value: "40"}}},
		})
	}()

	select {
	case resp := <-done:
		if resp.Type != 5 {
			t.Fatalf("response type = %d, want 5 (deferred)", resp.Type)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HandleInteraction blocked before the deferred ack: shared init ran before /volume routing")
	}

	release()
	// Wait for the worker to finish (persist AND send its follow-up) so no worker
	// goroutine outlives the test and reads config concurrently with other tests.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		v, _ := db.GetGuildSetting("g", "volume")
		mu.Lock()
		n := sends
		mu.Unlock()
		if v == "40" && n > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the deferred worker did not persist the volume and reply")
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
