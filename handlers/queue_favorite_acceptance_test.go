package handlers

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	sentry "github.com/getsentry/sentry-go"

	"beatbot/controller"
	"beatbot/youtube"
)

// runFavoritesQueue drives handleQueueFavorite for index 1 and returns the
// captured followup payload. Tests set the prepareQueueAdmission/addWithAdmission
// seams to shape the lifecycle outcome without a live connection.
func runFavoritesQueue(t *testing.T, f *testFixture) string {
	t.Helper()
	span := sentry.StartTransaction(context.Background(), "test")
	f.manager.handleQueueFavorite(context.Background(), span, &Interaction{
		GuildID: "test-guild",
		Member:  MemberData{User: UserData{ID: "test-user"}},
		Data:    InteractionData{},
	}, 1)
	return f.waitPayload(time.Second)
}

func withFavorite(f *testFixture) {
	f.db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
}

// TestFavoritesRejectedAdmissionHasNoQueuedClaim asserts a rejected token-bound
// insert sends an explicit failure follow-up and never the "Queued" success.
func TestFavoritesRejectedAdmissionHasNoQueuedClaim(t *testing.T) {
	for _, tc := range []struct {
		name string
		rej  controller.EnqueueRejection
		want string
	}{
		{"reset in progress", controller.EnqueueRejectedResetInProgress, "resetting"},
		{"stale admission", controller.EnqueueRejectedStaleAdmission, "player's state changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTestFixture()
			defer f.db.Close()
			withFavorite(f)

			enqueueCalled := false
			f.manager.addWithAdmission = func(context.Context, *controller.GuildPlayer, controller.QueueAdmissionToken, youtube.VideoResponse, string, string, string, []youtube.VideoResponse) controller.EnqueueResult {
				enqueueCalled = true
				return controller.EnqueueResult{Accepted: false, Rejection: tc.rej}
			}

			payload := runFavoritesQueue(t, f)
			if !enqueueCalled {
				t.Fatal("the token-bound insert was not attempted")
			}
			if !strings.Contains(payload, tc.want) {
				t.Fatalf("payload = %q, want %q", payload, tc.want)
			}
			if strings.Contains(payload, "Queued") {
				t.Fatalf("a rejected admission claimed success: %q", payload)
			}
			if strings.Contains(payload, "\"flags\":64") {
				t.Fatalf("reply sent ephemeral; the public defer makes this flow public: %q", payload)
			}
		})
	}
}

// TestFavoritesAcceptedSendsQueued asserts an accepted insertion sends the
// deterministic success reply (no persistence promise).
func TestFavoritesAcceptedSendsQueued(t *testing.T) {
	f := newTestFixture()
	defer f.db.Close()
	withFavorite(f)

	payload := runFavoritesQueue(t, f)
	if !strings.Contains(payload, "Queued **Song 1** from your favorites.") {
		t.Fatalf("payload = %q, want the Queued success reply", payload)
	}
}

// TestFavoritesVoiceReadinessErrors asserts readiness failures map to explicit
// follow-ups and never enqueue or claim success.
func TestFavoritesVoiceReadinessErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"not in voice", controller.ErrUserNotInVoiceChannel, "Join a voice channel first!"},
		{"reset", controller.ErrVoiceResetInProgress, "resetting"},
		{"busy", controller.ErrVoiceBusyInOtherChannel, "player is busy"},
		{"transition", controller.ErrVoiceTransitionInProgress, "player's state changed"},
		{"lifecycle changed", controller.ErrVoiceLifecycleChanged, "player's state changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTestFixture()
			defer f.db.Close()
			withFavorite(f)

			enqueueCalled := false
			f.manager.addWithAdmission = func(context.Context, *controller.GuildPlayer, controller.QueueAdmissionToken, youtube.VideoResponse, string, string, string, []youtube.VideoResponse) controller.EnqueueResult {
				enqueueCalled = true
				return controller.EnqueueResult{Accepted: true}
			}
			f.manager.prepareQueueAdmission = func(*controller.GuildPlayer, string) (controller.QueueAdmissionToken, error) {
				return controller.QueueAdmissionToken{}, tc.err
			}

			payload := runFavoritesQueue(t, f)
			if !strings.Contains(payload, tc.want) {
				t.Fatalf("payload = %q, want %q", payload, tc.want)
			}
			if strings.Contains(payload, "Queued") {
				t.Fatalf("readiness failure claimed success: %q", payload)
			}
			if enqueueCalled {
				t.Fatal("the insert must not run when readiness fails")
			}
			if strings.Contains(payload, "\"flags\":64") {
				t.Fatalf("reply sent ephemeral; the public defer makes this flow public: %q", payload)
			}
		})
	}
}

// TestFavoritesUnexpectedVoiceErrorIsGeneric asserts an unexpected readiness
// error returns the stable generic public copy with no raw diagnostic, and does
// not enqueue. Guards the default branch mutants that would leak err.Error().
func TestFavoritesUnexpectedVoiceErrorIsGeneric(t *testing.T) {
	f := newTestFixture()
	defer f.db.Close()
	withFavorite(f)

	const diagnostic = "upstream detail: SECRETTOKEN123"
	f.manager.prepareQueueAdmission = func(*controller.GuildPlayer, string) (controller.QueueAdmissionToken, error) {
		return controller.QueueAdmissionToken{}, errors.New(diagnostic)
	}
	enqueueCalled := false
	f.manager.addWithAdmission = func(context.Context, *controller.GuildPlayer, controller.QueueAdmissionToken, youtube.VideoResponse, string, string, string, []youtube.VideoResponse) controller.EnqueueResult {
		enqueueCalled = true
		return controller.EnqueueResult{Accepted: true}
	}

	payload := runFavoritesQueue(t, f)
	if !strings.Contains(payload, "Couldn't prepare the voice connection right now") {
		t.Fatalf("payload = %q, want the generic readiness-failure copy", payload)
	}
	if strings.Contains(payload, diagnostic) || strings.Contains(payload, "SECRETTOKEN123") || strings.Contains(payload, "upstream detail") {
		t.Fatalf("unexpected readiness error leaked a diagnostic into the reply: %q", payload)
	}
	if enqueueCalled {
		t.Fatal("admission ran on an unexpected readiness error")
	}
	if strings.Contains(payload, "\"flags\":64") {
		t.Fatalf("reply sent ephemeral; the public defer makes this flow public: %q", payload)
	}
}

// TestFavoritesNotInVoiceReplyContent asserts the not-in-voice reply content is
// exactly the deterministic copy. This is a content guard only: it does NOT
// prove the Gemini generation path is bypassed, because the Gemini client is
// uninitialized in tests and returns "" for both empty and nonempty content (no
// generator seam exists to inject a fake). The code passes empty content to skip
// generation; that distinction is not observable here.
func TestFavoritesNotInVoiceReplyContent(t *testing.T) {
	f := newTestFixture()
	defer f.db.Close()
	withFavorite(f)
	f.manager.prepareQueueAdmission = func(*controller.GuildPlayer, string) (controller.QueueAdmissionToken, error) {
		return controller.QueueAdmissionToken{}, controller.ErrUserNotInVoiceChannel
	}

	payload := runFavoritesQueue(t, f)
	if !strings.Contains(payload, "\"content\":\"Join a voice channel first! 🎤\"") {
		t.Fatalf("payload = %q, want the exact deterministic not-in-voice content", payload)
	}
}

// TestFavoritesQueueDeferIsPublic asserts the async /favorites song_number route
// defers publicly (no ephemeral flag), which is what makes every follow-up public.
func TestFavoritesQueueDeferIsPublic(t *testing.T) {
	f := newTestFixture()
	defer f.db.Close()
	withFavorite(f)

	it := &Interaction{
		Type:      2,
		GuildID:   "test-guild",
		ChannelID: "chan-1",
		Member:    MemberData{User: UserData{ID: "test-user", Username: "tester"}},
		Data:      InteractionData{Name: "favorites", Options: []InteractionOption{{Name: "song_number", Value: "1"}}},
	}
	resp := f.manager.HandleInteraction(it)
	if resp.Type != 5 {
		t.Fatalf("response type = %d, want 5 (deferred)", resp.Type)
	}
	if resp.Data.Flags != 0 {
		t.Fatalf("defer flags = %d, want 0 (public)", resp.Data.Flags)
	}
	_ = f.waitPayload(time.Second) // drain the async follow-up
}

// TestFavoritesNilPlayerReply asserts a failed player initialization returns an
// explicit reply instead of finishing the deferred interaction with none, and
// that neither readiness nor admission runs (so moving them before the guard
// cannot pass).
func TestFavoritesNilPlayerReply(t *testing.T) {
	f := newTestFixture()
	defer f.db.Close()
	withFavorite(f)
	f.manager.playerLookup = func(string) *controller.GuildPlayer { return nil }

	readinessCalled := false
	f.manager.prepareQueueAdmission = func(*controller.GuildPlayer, string) (controller.QueueAdmissionToken, error) {
		readinessCalled = true
		return controller.QueueAdmissionToken{}, nil
	}
	admissionCalled := false
	f.manager.addWithAdmission = func(context.Context, *controller.GuildPlayer, controller.QueueAdmissionToken, youtube.VideoResponse, string, string, string, []youtube.VideoResponse) controller.EnqueueResult {
		admissionCalled = true
		return controller.EnqueueResult{Accepted: true}
	}

	payload := runFavoritesQueue(t, f)
	if !strings.Contains(payload, "Couldn't prepare the player right now") {
		t.Fatalf("payload = %q, want the explicit player-init failure reply", payload)
	}
	if strings.Contains(payload, "\"flags\":64") {
		t.Fatalf("reply sent ephemeral; the public defer makes this flow public: %q", payload)
	}
	if readinessCalled {
		t.Fatal("readiness ran despite a nil player")
	}
	if admissionCalled {
		t.Fatal("admission ran despite a nil player")
	}
}

// TestFavoritesStaleVideoReplyIsPublic asserts the shared YouTube lookup failure
// is requested public under the public /favorites defer (no ephemeral flag).
func TestFavoritesStaleVideoReplyIsPublic(t *testing.T) {
	f := newTestFixture()
	defer f.db.Close()
	withFavorite(f)
	f.manager.youtubeVideoLookup = func(context.Context, string) (youtube.VideoResponse, error) {
		return youtube.VideoResponse{}, errors.New("video removed")
	}

	payload := runFavoritesQueue(t, f)
	if !strings.Contains(payload, "Couldn't fetch that video's details") {
		t.Fatalf("payload = %q, want the shared lookup failure message", payload)
	}
	if strings.Contains(payload, "\"flags\":64") {
		t.Fatalf("stale-video reply requested ephemeral under a public defer: %q", payload)
	}
}
