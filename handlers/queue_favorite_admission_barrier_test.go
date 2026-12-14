package handlers

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"beatbot/controller"
	"beatbot/youtube"
)

// TestFavoritesRouteWaitsForAdmissionAndReportsRejection drives the actual
// deferred route and pauses its worker at token-bound admission. It proves the
// public failure reply follows the rejected result and contains no success
// claim. The route has no worker-join seam, so this intentionally does not
// claim an exact count of all sends after the first captured reply.
func TestFavoritesRouteWaitsForAdmissionAndReportsRejection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rejection controller.EnqueueRejection
		want      string
	}{
		{"stale admission", controller.EnqueueRejectedStaleAdmission, "The player's state changed before this track could be queued. Please try again."},
		{"reset in progress", controller.EnqueueRejectedResetInProgress, "The player is resetting; please try again in a moment."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTestFixture()
			defer f.db.Close()
			withFavorite(f)

			admissionEntered := make(chan struct{})
			releaseAdmission := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseAdmission) }) }
			defer release()
			f.manager.addWithAdmission = func(context.Context, *controller.GuildPlayer, controller.QueueAdmissionToken, youtube.VideoResponse, string, string, string, []youtube.VideoResponse) controller.EnqueueResult {
				close(admissionEntered)
				<-releaseAdmission
				return controller.EnqueueResult{Accepted: false, Rejection: tc.rejection}
			}

			interaction := &Interaction{
				Type:      2,
				GuildID:   "test-guild",
				ChannelID: "channel-1",
				Token:     "interaction-token",
				Member:    MemberData{User: UserData{ID: "test-user", Username: "tester"}},
				Data:      InteractionData{Name: "favorites", Options: []InteractionOption{{Name: "song_number", Value: "1"}}},
			}
			responseCh := make(chan Response, 1)
			dispatchDone := make(chan struct{})
			go func() {
				responseCh <- f.manager.HandleInteraction(interaction)
				close(dispatchDone)
			}()
			defer func() {
				// If any assertion fails before normal release, free the blocked
				// admission worker before waiting for the route goroutine.
				release()
				select {
				case <-dispatchDone:
				case <-time.After(2 * time.Second):
					t.Error("HandleInteraction dispatch goroutine did not exit after admission release")
				}
			}()
			var response Response
			select {
			case response = <-responseCh:
			case <-time.After(2 * time.Second):
				t.Fatal("HandleInteraction did not return the deferred Type 5 response")
			}
			if response.Type != 5 || response.Data.Flags != 0 {
				t.Fatalf("deferred response = %+v, want public Type 5 with no flags", response)
			}

			select {
			case <-admissionEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("handler did not reach token-bound admission")
			}
			select {
			case payload := <-f.payloads:
				t.Fatalf("follow-up sent before the admission result: %q", payload)
			default:
			}

			release()
			payload := f.waitPayload(2 * time.Second)
			if payload == "" {
				t.Fatal("no public rejection follow-up was captured after admission was released")
			}
			if !strings.Contains(payload, tc.want) {
				t.Fatalf("rejection payload = %q, want %q", payload, tc.want)
			}
			if strings.Contains(payload, "Queued") {
				t.Fatalf("rejected admission claimed success: %q", payload)
			}
			if strings.Contains(payload, `"flags":64`) {
				t.Fatalf("public rejection follow-up requested ephemeral visibility: %q", payload)
			}
		})
	}
}
