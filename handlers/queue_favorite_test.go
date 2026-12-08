package handlers

import (
	"beatbot/audio"
	"beatbot/config"
	"beatbot/controller"
	"beatbot/database"
	"beatbot/discord"
	"beatbot/youtube"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/getsentry/sentry-go"
)

// CapturingTransport captures the JSON payload sent in the request body.
type CapturingTransport struct {
	CapturedPayloads chan string
}

func (t *CapturingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	t.CapturedPayloads <- string(body)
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

func setupTestManager() (*Manager, *database.Database, *controller.Controller, chan string) {
	db, err := database.New()
	if err != nil {
		panic(err)
	}

	ctrl, err := controller.NewController(db)
	if err != nil {
		panic(err)
	}

	payloads := make(chan string, 10)
	manager := &Manager{
		AppID:      "test-app",
		Controller: ctrl,
		Hints:      NewHints(),
		followupClient: &http.Client{
			Transport: &CapturingTransport{CapturedPayloads: payloads},
		},
	}
	return manager, db, ctrl, payloads
}

func TestHandleQueueFavorite_Scenarios(t *testing.T) {
	tests := []struct {
		name        string
		index       int
		voiceState  *discord.VoiceState
		wantPayload string
		wantEnqueue bool
		dbError     bool
		setup       func(manager *Manager, db *database.Database)
	}{
		{
			name:        "Out of range index",
			index:       99,
			voiceState:  &discord.VoiceState{ChannelID: "vc-1"},
			wantPayload: "That number isn't in your favorites list.",
			wantEnqueue: false,
		},
		{
			name:       "User not in voice channel",
			index:      1,
			voiceState: nil,
			setup: func(manager *Manager, db *database.Database) {
				db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
			},
			wantPayload: "Join a voice channel first! 🎤",
			wantEnqueue: false,
		},
		{
			name:       "Blocked video",
			index:      1,
			voiceState: &discord.VoiceState{ChannelID: "vc-1"},
			setup: func(manager *Manager, db *database.Database) {
				db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
				db.BlockVideo("test-guild", "v1", "Song 1", "url1")
			},
			wantPayload: "Song 1** is blocked from playing.",
			wantEnqueue: false,
		},
		{
			name:       "Valid enqueue",
			index:      1,
			voiceState: &discord.VoiceState{ChannelID: "vc-1"},
			setup: func(manager *Manager, db *database.Database) {
				db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
			},
			wantPayload: "Queued **Song 1** from your favorites.",
			wantEnqueue: true,
		},
		{
			name:       "Stale video",
			index:      1,
			voiceState: &discord.VoiceState{ChannelID: "vc-1"},
			setup: func(manager *Manager, db *database.Database) {
				db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
			},
			wantPayload: "Couldn't fetch that video's details.",
			wantEnqueue: false,
		},
		{
			name:       "Blocked-list DB error",
			index:      1,
			voiceState: &discord.VoiceState{ChannelID: "vc-1"},
			dbError:    true,
			setup: func(manager *Manager, db *database.Database) {
				db.AddFavorite("test-user", "test-guild", "v1", "Song 1", "url1")
			},
			wantPayload: "Couldn't verify the blocked-song list right now",
			wantEnqueue: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, db, _, payloads := setupTestManager()
			defer db.Close()

			userID := "test-user"
			guildID := "test-guild"

			if tt.setup != nil {
				tt.setup(manager, db)
			}

			enqueued := false
			manager.enqueueTrack = func(ctx context.Context, player *controller.GuildPlayer, video youtube.VideoResponse, userID, token, appID string) {
				enqueued = true
			}

			manager.youtubeVideoLookup = func(ctx context.Context, id string) (youtube.VideoResponse, error) {
				if tt.name == "Stale video" {
					return youtube.VideoResponse{}, context.DeadlineExceeded
				}
				return youtube.VideoResponse{VideoID: id, Title: "Song 1"}, nil
			}

			manager.GetMemberVoiceStateFunc = func(userId *string, guildId *string) (*discord.VoiceState, error) {
				return tt.voiceState, nil
			}

			if tt.dbError {
				manager.blockedVideoLookup = func(guildID string) (map[string]bool, error) {
					return nil, errors.New("blocked-list lookup failed")
				}
			}

			// Inject a no-goroutine player so the handler never starts the real
			// player's background listeners (which would race global config).
			voiceChannelID := "vc-1"
			fakePlayer := &controller.GuildPlayer{
				Queue:           &controller.GuildQueue{},
				Player:          &audio.Player{},
				VoiceConnection: &discordgo.VoiceConnection{},
				VoiceChannelID:  &voiceChannelID,
			}
			manager.playerLookup = func(guildID string) *controller.GuildPlayer {
				return fakePlayer
			}

			interaction := &Interaction{
				GuildID: guildID,
				Member:  MemberData{User: UserData{ID: userID}},
				Data:    InteractionData{},
			}

			span := sentry.StartTransaction(context.Background(), "test")
			manager.handleQueueFavorite(context.Background(), span, interaction, tt.index)

			// Drain channel and verify
			var captured string
			select {
			case captured = <-payloads:
			default:
			}

			if !strings.Contains(captured, tt.wantPayload) {
				t.Errorf("%s: Expected payload to contain %q, got: %s", tt.name, tt.wantPayload, captured)
			}

			if enqueued != tt.wantEnqueue {
				t.Errorf("%s: Expected enqueue=%v, got=%v", tt.name, tt.wantEnqueue, enqueued)
			}
		})
	}
}
