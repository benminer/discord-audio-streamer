package handlers

import (
	"context"
	"strings"
	"testing"
	"time"

	sentry "github.com/getsentry/sentry-go"

	"beatbot/controller"
	"beatbot/youtube"
)

// runFavoritesQueue drives handleQueueFavorite for index 1 and returns the
// captured followup payload. Tests set the ensureVoiceReady/addWithReadiness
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
		{"stale readiness", controller.EnqueueRejectedStaleReadiness, "voice connection changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTestFixture()
			defer f.db.Close()
			withFavorite(f)

			enqueueCalled := false
			f.manager.addWithReadiness = func(context.Context, *controller.GuildPlayer, controller.VoiceReadinessToken, youtube.VideoResponse, string, string, string, []youtube.VideoResponse) controller.EnqueueResult {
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
		{"busy", controller.ErrVoiceBusyInOtherChannel, "voice connection changed"},
		{"transition", controller.ErrVoiceTransitionInProgress, "voice connection changed"},
		{"lifecycle changed", controller.ErrVoiceLifecycleChanged, "voice connection changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTestFixture()
			defer f.db.Close()
			withFavorite(f)

			enqueueCalled := false
			f.manager.addWithReadiness = func(context.Context, *controller.GuildPlayer, controller.VoiceReadinessToken, youtube.VideoResponse, string, string, string, []youtube.VideoResponse) controller.EnqueueResult {
				enqueueCalled = true
				return controller.EnqueueResult{Accepted: true}
			}
			f.manager.ensureVoiceReady = func(*controller.GuildPlayer, string) (controller.VoiceReadinessToken, error) {
				return controller.VoiceReadinessToken{}, tc.err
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
		})
	}
}
