package handlers

import (
	"beatbot/audio"
	"beatbot/config"
	"beatbot/controller"
	"beatbot/database"
	"beatbot/discord"
	"beatbot/youtube"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/getsentry/sentry-go"
)

// capturingTransport records outgoing followup payloads and reports each send.
type capturingTransport struct {
	payloads chan string
	onSend   func(string)
}

func (t *capturingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	payload := string(body)
	// Record the event BEFORE publishing the payload: a receiver that observes
	// the payload must also observe the send event, so ordering assertions that
	// read the event log after receiving cannot miss the "followup" record.
	if t.onSend != nil {
		t.onSend(payload)
	}
	t.payloads <- payload
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(`{}`)),
	}, nil
}

func TestMain(m *testing.M) {
	os.Setenv("DISCORD_PUBLIC_KEY", "dummy")
	os.Setenv("DISCORD_BOT_TOKEN", "dummy")
	os.Setenv("DB_PATH", ":memory:")
	config.NewConfig()
	os.Exit(m.Run())
}

// testFixture is an offline Manager: no Controller (which would open a live
// Discord session) and no real player (whose background goroutines read global
// config). Database, lookups and the player are injected through the seams.
type testFixture struct {
	manager  *Manager
	db       *database.Database
	payloads chan string

	mu     sync.Mutex
	events []string
}

func newTestFixture() *testFixture {
	db, err := database.New()
	if err != nil {
		panic(err)
	}
	f := &testFixture{db: db, payloads: make(chan string, 16)}
	voiceChannelID := "vc-1"
	fakePlayer := &controller.GuildPlayer{
		Queue:           &controller.GuildQueue{},
		Player:          &audio.Player{},
		VoiceConnection: &discordgo.VoiceConnection{},
		VoiceChannelID:  &voiceChannelID,
	}
	f.manager = &Manager{
		AppID:    "test-app",
		Hints:    NewHints(),
		dbLookup: func() *database.Database { return db },
		followupClient: &http.Client{
			Transport: &capturingTransport{payloads: f.payloads, onSend: func(string) { f.record("followup") }},
		},
		playerLookup: func(string) *controller.GuildPlayer { return fakePlayer },
		youtubeVideoLookup: func(_ context.Context, id string) (youtube.VideoResponse, error) {
			return youtube.VideoResponse{VideoID: id, Title: "Song 1"}, nil
		},
		// Default: voice is ready; no real connection.
		prepareQueueAdmission: func(*controller.GuildPlayer, string) (controller.QueueAdmissionToken, error) {
			return controller.QueueAdmissionToken{}, nil
		},
		// Default: the controller accepts the token-bound insert.
		addWithAdmission: func(context.Context, *controller.GuildPlayer, controller.QueueAdmissionToken, youtube.VideoResponse, string, string, string, []youtube.VideoResponse) controller.EnqueueResult {
			f.record("enqueue")
			return controller.EnqueueResult{Accepted: true}
		},
		enqueueTrack: func(context.Context, *controller.GuildPlayer, youtube.VideoResponse, string, string, string) {
			f.record("enqueue")
		},
	}
	return f
}

func (f *testFixture) record(event string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
}

func (f *testFixture) eventOrder() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *testFixture) enqueueCount() int {
	n := 0
	for _, e := range f.eventOrder() {
		if e == "enqueue" {
			n++
		}
	}
	return n
}

func (f *testFixture) waitPayload(timeout time.Duration) string {
	select {
	case p := <-f.payloads:
		return p
	case <-time.After(timeout):
		return ""
	}
}

func TestHandleQueueFavorite_Scenarios(t *testing.T) {
	tests := []struct {
		name             string
		index            int
		voiceState       *discord.VoiceState
		wantPayload      string
		wantEnqueue      bool
		staleLookup      bool
		dbError          bool
		blockInVoiceHook bool
		errorAfterVoice  bool
		setup            func(db *database.Database)
	}{
		{
			name:        "Out of range index",
			index:       99,
			voiceState:  &discord.VoiceState{ChannelID: "vc-1"},
			wantPayload: "That number isn't in your favorites list.",
		},
		{
			name:       "User not in voice channel",
			index:      1,
			voiceState: nil,
			setup: func(db *database.Database) {
				db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
			},
			wantPayload: "Join a voice channel first! 🎤",
		},
		{
			name:       "Blocked video",
			index:      1,
			voiceState: &discord.VoiceState{ChannelID: "vc-1"},
			setup: func(db *database.Database) {
				db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
				db.BlockVideo("test-guild", "v1", "Song 1", "url1")
			},
			wantPayload: "Song 1** is blocked from playing.",
		},
		{
			name:       "Valid enqueue",
			index:      1,
			voiceState: &discord.VoiceState{ChannelID: "vc-1"},
			setup: func(db *database.Database) {
				db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
			},
			wantPayload: "Queued **Song 1** from your favorites.",
			wantEnqueue: true,
		},
		{
			name:        "Stale video",
			index:       1,
			voiceState:  &discord.VoiceState{ChannelID: "vc-1"},
			staleLookup: true,
			setup: func(db *database.Database) {
				db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
			},
			wantPayload: "Couldn't fetch that video's details.",
		},
		{
			name:       "Blocked-list DB error",
			index:      1,
			voiceState: &discord.VoiceState{ChannelID: "vc-1"},
			dbError:    true,
			setup: func(db *database.Database) {
				db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
			},
			wantPayload: "Couldn't verify the blocked-song list right now",
		},
		{
			name:             "Blocked during voice join (revalidated)",
			index:            1,
			voiceState:       &discord.VoiceState{ChannelID: "vc-1"},
			blockInVoiceHook: true,
			setup: func(db *database.Database) {
				db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
			},
			wantPayload: "Song 1** is blocked from playing.",
			wantEnqueue: false,
		},
		{
			name:            "Blocked-list error on revalidation",
			index:           1,
			voiceState:      &discord.VoiceState{ChannelID: "vc-1"},
			errorAfterVoice: true,
			setup: func(db *database.Database) {
				db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
			},
			wantPayload: "Couldn't verify the blocked-song list right now",
			wantEnqueue: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newTestFixture()
			defer f.db.Close()

			if tt.setup != nil {
				tt.setup(f.db)
			}
			if tt.staleLookup {
				f.manager.youtubeVideoLookup = func(context.Context, string) (youtube.VideoResponse, error) {
					return youtube.VideoResponse{}, context.DeadlineExceeded
				}
			}
			if tt.dbError {
				f.manager.blockedVideoLookup = func(string) (map[string]bool, error) {
					return nil, errors.New("blocked-list lookup failed")
				}
			}
			// The block / revalidation-error scenarios take effect in the voice
			// hook, which runs AFTER the admission check and before the
			// revalidation read. This pins that a revalidation really happens
			// after the voice step: an implementation that only checked before
			// voice would never observe the block and would wrongly enqueue.
			afterVoice := false
			f.manager.prepareQueueAdmission = func(*controller.GuildPlayer, string) (controller.QueueAdmissionToken, error) {
				if tt.blockInVoiceHook {
					if err := f.db.BlockVideo("test-guild", "v1", "Song 1", "url1"); err != nil {
						return controller.QueueAdmissionToken{}, err
					}
				}
				afterVoice = true
				if tt.voiceState == nil {
					return controller.QueueAdmissionToken{}, controller.ErrUserNotInVoiceChannel
				}
				return controller.QueueAdmissionToken{}, nil
			}
			if tt.errorAfterVoice {
				// Admission read succeeds against the real database; only the
				// read after the voice step fails, so the scenario fails unless a
				// post-voice revalidation read actually runs.
				f.manager.blockedVideoLookup = func(guildID string) (map[string]bool, error) {
					if afterVoice {
						return nil, errors.New("blocked-list lookup failed after voice")
					}
					return f.db.GetBlockedVideoIDs(guildID)
				}
			}

			interaction := &Interaction{
				GuildID: "test-guild",
				Member:  MemberData{User: UserData{ID: "test-user"}},
				Data:    InteractionData{},
			}

			span := sentry.StartTransaction(context.Background(), "test")
			f.manager.handleQueueFavorite(context.Background(), span, interaction, tt.index)

			if payload := f.waitPayload(500 * time.Millisecond); !strings.Contains(payload, tt.wantPayload) {
				t.Errorf("%s: payload = %q, want to contain %q", tt.name, payload, tt.wantPayload)
			}
			if got := f.enqueueCount() > 0; got != tt.wantEnqueue {
				t.Errorf("%s: enqueued = %v, want %v", tt.name, got, tt.wantEnqueue)
			}
		})
	}
}

// TestFavoritesRouteNumericOption exercises the full dispatch path with a
// numeric JSON song_number and asserts the enqueue happens before the
// confirmation reply.
func TestFavoritesRouteNumericOption(t *testing.T) {
	f := newTestFixture()
	defer f.db.Close()
	f.db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")

	raw := `{"guild_id":"test-guild","member":{"user":{"id":"test-user","username":"tester"}},` +
		`"data":{"name":"favorites","options":[{"name":"song_number","value":1}]}}`
	var it Interaction
	if err := json.Unmarshal([]byte(raw), &it); err != nil {
		t.Fatalf("unmarshal interaction: %v", err)
	}
	if got := it.Data.Options[0].Value; got != "1" {
		t.Fatalf("numeric option value = %q, want %q", got, "1")
	}

	resp := f.manager.HandleInteraction(&it)
	if resp.Type != 5 {
		t.Fatalf("response type = %d, want 5 (deferred)", resp.Type)
	}

	payload := f.waitPayload(time.Second)
	if !strings.Contains(payload, "Queued **Song 1** from your favorites.") {
		t.Fatalf("payload = %q", payload)
	}
	if order := f.eventOrder(); len(order) != 2 || order[0] != "enqueue" || order[1] != "followup" {
		t.Fatalf("event order = %v, want [enqueue followup]", order)
	}
}

// TestFavoritesRouteListingAndInvalidOption covers the option-less listing and
// a supplied-but-invalid index through dispatch.
func TestFavoritesRouteListingAndInvalidOption(t *testing.T) {
	f := newTestFixture()
	defer f.db.Close()
	f.db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")

	var listed Interaction
	raw := `{"guild_id":"test-guild","member":{"user":{"id":"test-user","username":"tester"}},` +
		`"data":{"name":"favorites"}}`
	if err := json.Unmarshal([]byte(raw), &listed); err != nil {
		t.Fatalf("unmarshal listing interaction: %v", err)
	}
	if resp := f.manager.HandleInteraction(&listed); resp.Type != 4 || !strings.Contains(resp.Data.Content, "Your Favorites") {
		t.Fatalf("listing response = %+v, want sync Type 4 favorites list", resp)
	}

	var invalid Interaction
	rawInvalid := `{"guild_id":"test-guild","member":{"user":{"id":"test-user","username":"tester"}},` +
		`"data":{"name":"favorites","options":[{"name":"song_number","value":"nope"}]}}`
	if err := json.Unmarshal([]byte(rawInvalid), &invalid); err != nil {
		t.Fatalf("unmarshal invalid interaction: %v", err)
	}
	if resp := f.manager.HandleInteraction(&invalid); resp.Type != 5 {
		t.Fatalf("invalid option response type = %d, want 5 (deferred)", resp.Type)
	}
	if payload := f.waitPayload(time.Second); !strings.Contains(payload, "That number isn't in your favorites list.") {
		t.Fatalf("invalid option payload = %q", payload)
	}
}

// lockHeld reports whether this fixture's guild admission lock is currently
// held, touching the raw mutex so it does not emit observer events.
func (f *testFixture) lockHeld(guildID string) bool {
	lock := f.manager.guildAdmissionLock(guildID)
	if lock.mu.TryLock() {
		lock.mu.Unlock()
		return false
	}
	return true
}

// TestFavoritesAdmissionLockHeldAcrossRecheckAndEnqueue asserts the blocklist
// recheck AND the enqueue both run while the guild admission lock is held, so a
// /neverplay block write cannot commit between them and no early unlock occurs
// before insertion.
func TestFavoritesAdmissionLockHeldAcrossRecheckAndEnqueue(t *testing.T) {
	const guildID = "lock-scope-guild"
	f := newTestFixture()
	defer f.db.Close()
	f.db.AddFavorite("test-user", guildID, "v1", "Song 1", "url1")

	calls := 0
	recheckHeldLock := false
	f.manager.blockedVideoLookup = func(g string) (map[string]bool, error) {
		calls++
		if calls == 2 { // the post-voice recheck
			recheckHeldLock = f.lockHeld(g)
		}
		return f.db.GetBlockedVideoIDs(g)
	}
	enqueueHeldLock := false
	f.manager.addWithAdmission = func(context.Context, *controller.GuildPlayer, controller.QueueAdmissionToken, youtube.VideoResponse, string, string, string, []youtube.VideoResponse) controller.EnqueueResult {
		enqueueHeldLock = f.lockHeld(guildID)
		f.record("enqueue")
		return controller.EnqueueResult{Accepted: true}
	}

	interaction := &Interaction{
		GuildID: guildID,
		Member:  MemberData{User: UserData{ID: "test-user"}},
		Data:    InteractionData{},
	}
	span := sentry.StartTransaction(context.Background(), "test")
	f.manager.handleQueueFavorite(context.Background(), span, interaction, 1)

	if calls < 2 {
		t.Fatalf("blocklist reads = %d, want at least 2 (admission + recheck)", calls)
	}
	if !recheckHeldLock {
		t.Fatal("recheck did not run while holding the guild admission lock")
	}
	if !enqueueHeldLock {
		t.Fatal("enqueue ran after the admission lock was released (early unlock)")
	}
}

func snapshotEvents(mu *sync.Mutex, events []string) []string {
	mu.Lock()
	defer mu.Unlock()
	return append([]string(nil), events...)
}

// TestFavoritesAdmissionSingleLockLifetime uses lock instrumentation to assert
// exactly one acquisition and one release per handler call, with the enqueue
// strictly between them. A release/reacquire between the recheck and the
// enqueue adds extra acquire/release events and fails; an enqueue outside the
// lock changes the ordering and fails.
func TestFavoritesAdmissionSingleLockLifetime(t *testing.T) {
	const guildID = "lifetime-guild"
	f := newTestFixture()
	defer f.db.Close()
	f.db.AddFavorite("test-user", guildID, "v1", "Song 1", "url1")

	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	f.manager.admissionLockObserver = func(event, g string) {
		if g == guildID {
			record(event)
		}
	}
	f.manager.addWithAdmission = func(context.Context, *controller.GuildPlayer, controller.QueueAdmissionToken, youtube.VideoResponse, string, string, string, []youtube.VideoResponse) controller.EnqueueResult {
		record("enqueue")
		return controller.EnqueueResult{Accepted: true}
	}

	span := sentry.StartTransaction(context.Background(), "test")
	f.manager.handleQueueFavorite(context.Background(), span, &Interaction{
		GuildID: guildID,
		Member:  MemberData{User: UserData{ID: "test-user"}},
	}, 1)

	if got, want := snapshotEvents(&mu, events), []string{"acquire", "enqueue", "release"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("admission lock lifetime events = %v, want %v", got, want)
	}
}

// TestGuildAdmissionLockReleasedAfterPanic asserts a recovered panic inside the
// protected recheck/enqueue section does not leak the guild admission lock.
func TestGuildAdmissionLockReleasedAfterPanic(t *testing.T) {
	const guildID = "panic-recovery-guild"
	f := newTestFixture()
	defer f.db.Close()
	f.db.AddFavorite("test-user", guildID, "v1", "Song 1", "url1")

	calls := 0
	f.manager.blockedVideoLookup = func(g string) (map[string]bool, error) {
		calls++
		if calls == 2 { // panic inside the locked recheck
			panic("injected recheck panic")
		}
		return f.db.GetBlockedVideoIDs(g)
	}

	interaction := &Interaction{
		GuildID: guildID,
		Member:  MemberData{User: UserData{ID: "test-user"}},
		Data:    InteractionData{},
	}
	span := sentry.StartTransaction(context.Background(), "test")
	// handleQueueFavorite recovers the panic internally.
	f.manager.handleQueueFavorite(context.Background(), span, interaction, 1)

	if f.lockHeld(guildID) {
		t.Fatal("admission lock leaked after a recovered panic")
	}
}

// TestNeverPlayOwnsAdmissionLockAtWrite asserts the admission lock is held at
// the actual block write (via the blockVideoWrite seam) and that the write sits
// in exactly one lock lifetime via instrumentation. Moving the write outside
// the lock fails the ownership check; splitting the section fails the lifetime
// ordering check.
func TestNeverPlayOwnsAdmissionLockAtWrite(t *testing.T) {
	const guildID = "neverplay-write-guild"
	f := newTestFixture()
	defer f.db.Close()

	item := &controller.GuildQueueItem{Video: youtube.VideoResponse{VideoID: "v1", Title: "Song 1"}}
	f.manager.playerLookup = func(string) *controller.GuildPlayer {
		return &controller.GuildPlayer{
			Player:      &audio.Player{},
			Queue:       &controller.GuildQueue{},
			CurrentItem: item,
		}
	}

	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	f.manager.admissionLockObserver = func(event, g string) {
		if g == guildID {
			record(event)
		}
	}
	f.manager.blockVideoWrite = func(g, videoID, title, url string) error {
		if f.lockHeld(guildID) {
			record("write")
		} else {
			record("write-unlocked")
		}
		return f.db.BlockVideo(g, videoID, title, url)
	}

	resp := f.manager.handleNeverPlay(&Interaction{
		GuildID: guildID,
		Member:  MemberData{User: UserData{ID: "test-user"}},
	})
	if !strings.Contains(resp.Data.Content, "has been blocked") {
		t.Fatalf("handleNeverPlay response = %q", resp.Data.Content)
	}
	if got, want := snapshotEvents(&mu, events), []string{"acquire", "write", "release"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("admission lock lifetime events = %v, want %v", got, want)
	}
	blocked, err := f.db.GetBlockedVideoIDs(guildID)
	if err != nil {
		t.Fatalf("GetBlockedVideoIDs: %v", err)
	}
	if !blocked["v1"] {
		t.Fatal("video was not blocked after handleNeverPlay")
	}
}

// TestAdmissionLockNotStrandedByAcquireObserverPanic asserts an acquire-observer
// panic cannot strand the mutex: the deferred unlock is registered before the
// callback runs.
func TestAdmissionLockNotStrandedByAcquireObserverPanic(t *testing.T) {
	const guildID = "observer-acquire-panic-guild"
	f := newTestFixture()
	defer f.db.Close()
	f.manager.admissionLockObserver = func(event, g string) {
		if event == "acquire" {
			panic("acquire observer panic")
		}
	}

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		f.manager.withGuildAdmissionLock(guildID, func() {})
	}()
	if got, ok := recovered.(string); !ok || got != "acquire observer panic" {
		t.Fatalf("recovered = %v, want the injected acquire panic", recovered)
	}
	if f.lockHeld(guildID) {
		t.Fatal("mutex stranded by an acquire observer panic")
	}
}

// TestAdmissionLockNotStrandedByReleaseObserverPanic asserts a release-observer
// panic still releases the underlying mutex, because the raw unlock is deferred
// before the release callback runs.
func TestAdmissionLockNotStrandedByReleaseObserverPanic(t *testing.T) {
	const guildID = "observer-release-panic-guild"
	f := newTestFixture()
	defer f.db.Close()
	f.manager.admissionLockObserver = func(event, g string) {
		if event == "release" {
			panic("release observer panic")
		}
	}

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		f.manager.withGuildAdmissionLock(guildID, func() {})
	}()
	if got, ok := recovered.(string); !ok || got != "release observer panic" {
		t.Fatalf("recovered = %v, want the injected release panic", recovered)
	}
	if f.lockHeld(guildID) {
		t.Fatal("mutex stranded by a release observer panic")
	}
}

// TestAdmissionLockNotStrandedByAcquireObserverGoexit asserts a runtime.Goexit
// in the acquire observer still releases the mutex. The Goexit runs in its own
// goroutine so it does not abort the test goroutine.
func TestAdmissionLockNotStrandedByAcquireObserverGoexit(t *testing.T) {
	const guildID = "observer-acquire-goexit-guild"
	f := newTestFixture()
	defer f.db.Close()
	f.manager.admissionLockObserver = func(event, g string) {
		if event == "acquire" {
			runtime.Goexit()
		}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.manager.withGuildAdmissionLock(guildID, func() {})
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Goexit goroutine did not finish")
	}

	if f.lockHeld(guildID) {
		t.Fatal("mutex stranded by an acquire observer runtime.Goexit")
	}
}
