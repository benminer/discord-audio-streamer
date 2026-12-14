package handlers

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	sentry "github.com/getsentry/sentry-go"
	log "github.com/sirupsen/logrus"

	"beatbot/applemusic"
	"beatbot/config"
	"beatbot/controller"
	"beatbot/database"
	"beatbot/discord"
	"beatbot/gemini"
	"beatbot/sentryhelper"
	"beatbot/youtube"
)

type Response struct {
	Type int          `json:"type"`
	Data ResponseData `json:"data"`
}

type ResponseData struct {
	Content string `json:"content"`
	Flags   int    `json:"flags"`
}

type InteractionOption struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// UnmarshalJSON accepts an option value delivered as a JSON string, number, or
// boolean. Discord sends INTEGER option values as raw JSON numbers (and
// BOOLEAN as raw JSON booleans), which a plain string field would reject,
// aborting the whole interaction parse. Values are normalized to their string
// form so existing callers keep working unchanged; an absent or JSON null
// value yields the empty string.
func (o *InteractionOption) UnmarshalJSON(data []byte) error {
	var raw struct {
		Name  string          `json:"name"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	// Always reset: Unmarshal may reuse a receiver, and a stale Value would
	// otherwise leak into an option whose payload omits the field.
	o.Name = raw.Name
	o.Value = ""
	if len(raw.Value) == 0 || string(raw.Value) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw.Value, &s); err == nil {
		o.Value = s
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(raw.Value, &n); err == nil {
		o.Value = n.String()
		return nil
	}
	var b bool
	if err := json.Unmarshal(raw.Value, &b); err == nil {
		o.Value = strconv.FormatBool(b)
		return nil
	}
	// Unexpected JSON shape: keep the raw text rather than failing the whole parse.
	o.Value = string(raw.Value)
	return nil
}

// StringOrInt is a custom type that can unmarshal from either a string or number in JSON
type StringOrInt string

func (s *StringOrInt) UnmarshalJSON(data []byte) error {
	// Try to unmarshal as a string first
	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		*s = StringOrInt(str)
		return nil
	}

	// If that fails, try to unmarshal as a number
	var num int64
	if err := json.Unmarshal(data, &num); err == nil {
		*s = StringOrInt(fmt.Sprintf("%d", num))
		return nil
	}

	return fmt.Errorf("cannot unmarshal %s into StringOrInt", string(data))
}

type InteractionData struct {
	ID            StringOrInt         `json:"id"`
	Name          string              `json:"name"`
	Type          int                 `json:"type"`
	Options       []InteractionOption `json:"options"`
	CustomID      string              `json:"custom_id"`
	ComponentType int                 `json:"component_type"`
}

type UserData struct {
	ID         string `json:"id"`
	Username   string `json:"username"`
	Avatar     string `json:"avatar"`
	GlobalName string `json:"global_name"`
}

type MemberData struct {
	User     UserData `json:"user"`
	Roles    []string `json:"roles"`
	JoinedAt string   `json:"joined_at"`
	Nick     *string  `json:"nick"`
}

type Interaction struct {
	ApplicationID string          `json:"application_id"`
	Type          int             `json:"type"`
	Data          InteractionData `json:"data"`
	Token         string          `json:"token"`
	Member        MemberData      `json:"member"`
	Version       int             `json:"version"`
	GuildID       string          `json:"guild_id"`
	ChannelID     string          `json:"channel_id"`
}

type Options struct {
	EnforceVoiceChannel bool
}

type Manager struct {
	AppID      string
	PublicKey  string
	BotToken   string
	Controller *controller.Controller
	Hints      *Hints

	youtubeVideoLookup    func(context.Context, string) (youtube.VideoResponse, error)
	youtubePlaylistLookup func(context.Context, string, int) (*youtube.PlaylistResult, error)

	// appleMusicArtistLookup resolves an Apple Music artist's top songs. Tests
	// override it to exercise the artist queue flow without hitting Apple Music.
	appleMusicArtistLookup func(context.Context, string, string) (*applemusic.ArtistTopSongs, error)
	// youtubeSearch performs a single YouTube search. Tests override it to
	// exercise collection partial-failure handling without hitting YouTube.
	youtubeSearch func(context.Context, string) []youtube.VideoResponse

	// followupSender delivers a followup payload to Discord. Tests override it to
	// capture outgoing followups for this manager without touching global HTTP.
	// Nil uses the production webhook POST.
	followupSender func(url string, payload []byte) error
	// followupClient is the HTTP client used for the default followup POST.
	// Tests set it to a client with a stub transport to exercise the default
	// branch without mutating global HTTP state. Nil uses http.Post.
	followupClient *http.Client
	// enqueueTrack adds a resolved track to the player's queue. Tests override it
	// to capture enqueues for this manager without a real player. Nil uses
	// player.Add. Only the Apple collection pipeline uses this seam.
	enqueueTrack func(ctx context.Context, player *controller.GuildPlayer, video youtube.VideoResponse, userID, token, appID string)

	// GetMemberVoiceStateFunc resolves a member's voice state. Tests override it
	// to exercise voice preconditions without hitting the Discord API. Nil uses
	// discord.GetMemberVoiceState.
	GetMemberVoiceStateFunc func(userId *string, guildId *string) (*discord.VoiceState, error)

	// playerLookup resolves a guild's player. Tests override it to inject a
	// player without starting the real player's background goroutines. Nil uses
	// Controller.GetPlayer.
	playerLookup func(guildID string) *controller.GuildPlayer
	// blockedVideoLookup returns a guild's blocked video IDs. Tests override it
	// to exercise the blocked-list failure path without a raw database hook. Nil
	// reads from the controller's database.
	blockedVideoLookup func(guildID string) (map[string]bool, error)
	// dbLookup resolves the database. Tests override it to supply a database
	// without constructing a real Controller (which opens a Discord session).
	// Nil uses Controller.GetDB.
	dbLookup func() *database.Database
	// toneLookup resolves a guild's free-text tone. Tests override it to observe
	// whether a command performs a tone lookup without touching a database. Nil
	// uses the database-backed toneFor.
	toneLookup func(guildID string) string
	// toneWriter persists a guild's tone. Tests override it to observe or
	// serialize the deferred write. Nil uses the database.
	toneWriter func(guildID, value string) error
	// writeGuildVolume persists a guild's volume. Tests override it to add a
	// deterministic write barrier; nil uses Database.SetGuildSetting.
	writeGuildVolume func(db *database.Database, guildID string, volume int) error
	// blockVideoWrite writes a guild's never-play block. Tests override it to
	// assert the admission lock is held at the actual write. Nil uses
	// Database.BlockVideo.
	blockVideoWrite func(guildID, videoID, title, url string) error
	// admissionLockObserver, when set (tests), observes admission lock
	// acquisitions and releases as ("acquire"|"release", guildID). It is
	// fixture-local and bound into each lock at creation; nil in production.
	admissionLockObserver func(event, guildID string)
	// admissionLocksMu guards admissionLocks.
	admissionLocksMu sync.Mutex
	// admissionLocks holds this Manager's per-guild admission locks.
	admissionLocks map[string]*admissionLock

	// prepareQueueAdmission resolves the requester's queue admission for the
	// player. Tests override it to exercise admission errors without a live
	// connection; nil calls player.PrepareQueueAdmission(userID).
	prepareQueueAdmission func(player *controller.GuildPlayer, userID string) (controller.QueueAdmissionToken, error)
	// addWithAdmission inserts a token-bound item and reports acceptance. Tests
	// override it to exercise accepted/rejected admissions offline; nil calls
	// player.AddWithAdmission.
	addWithAdmission func(ctx context.Context, player *controller.GuildPlayer, token controller.QueueAdmissionToken, video youtube.VideoResponse, userID, interactionToken, appID string, fallbacks []youtube.VideoResponse) controller.EnqueueResult
}

func NewManager(appID string, controller *controller.Controller) *Manager {
	publicKey := config.Config.Discord.PublicKey
	botToken := config.Config.Discord.BotToken

	if publicKey == "" || botToken == "" {
		log.Fatal("DISCORD_PUBLIC_KEY and DISCORD_BOT_TOKEN must be set")
		os.Exit(1)
	}

	return &Manager{
		AppID:      appID,
		PublicKey:  publicKey,
		BotToken:   botToken,
		Controller: controller,
		Hints:      NewHints(),
	}
}

func (manager *Manager) VerifyDiscordRequest(signature, timestamp string, body []byte) bool {
	pubKeyBytes, err := hex.DecodeString(manager.PublicKey)
	if err != nil {
		log.Errorf("Error decoding public key: %v", err)
		return false
	}

	signatureBytes, err := hex.DecodeString(signature)
	if err != nil {
		log.Errorf("Error decoding signature: %v", err)
		return false
	}

	message := []byte(timestamp + string(body))
	return ed25519.Verify(pubKeyBytes, message, signatureBytes)
}

func (manager *Manager) ParseInteraction(body []byte) (*Interaction, error) {
	var interaction Interaction
	if err := json.Unmarshal(body, &interaction); err != nil {
		log.Errorf("Error unmarshalling interaction: %v", err)
		return nil, err
	}
	return &interaction, nil
}

// knownPersistentCommands are the recognized commands that read the database or
// initialize the guild player. Unknown command names are deliberately excluded so
// they reach the default "don't know how to handle" response instead of a
// database error.
var knownPersistentCommands = map[string]bool{
	"queue": true, "play": true, "view": true, "remove": true, "clear": true,
	"skip": true, "pause": true, "stop": true, "volume": true, "resume": true,
	"reset": true, "shuffle": true, "radio": true, "loop": true, "history": true,
	"leaderboard": true, "topsongs": true, "lyrics": true, "recommend": true,
	"request": true, "neverplay": true, "favorite": true, "favorites": true,
	"unfavorite": true, "announce": true, "voice-demo": true, "voices": true,
	"tone": true,
}

// chartsPlayRequested reports whether /charts was invoked in play mode. It is the
// single predicate for the "play" option, shared with handleCharts.
func chartsPlayRequested(interaction *Interaction) bool {
	for _, opt := range interaction.Data.Options {
		if opt.Name == "play" {
			return strings.EqualFold(opt.Value, "true")
		}
	}
	return false
}

// interactionNeedsPersistence reports whether the interaction would read the
// database or initialize the guild player. It must not gate interactions whose
// validation runs first (unknown commands; malformed, mismatched or unknown
// components) nor routes that only touch the player conditionally (/charts
// display mode).
func interactionNeedsPersistence(interaction *Interaction) bool {
	if interaction.Type == 3 {
		// Validate first: invalid, mismatched and unknown buttons must reach
		// handleMessageComponent's own responses. Only recognized playback
		// buttons initialize the player.
		action, guildID, ok := discord.ParseButtonCustomID(interaction.Data.CustomID)
		if !ok || guildID != interaction.GuildID {
			return false
		}
		switch action {
		case "playpause", "skip", "stop":
			return true
		default:
			return false
		}
	}
	switch interaction.Data.Name {
	case "ping", "help":
		return false
	case "charts":
		return chartsPlayRequested(interaction)
	default:
		return knownPersistentCommands[interaction.Data.Name]
	}
}

// interactionNeedsPlayer reports whether the pre-dispatch last-text-channel
// tracking (which initializes the guild player through the database) is needed
// for this interaction. Commands that never touch the player skip it, so a cold
// guild interaction (/ping, /tone) does not pay the GetPlayer database cost.
func interactionNeedsPlayer(interaction *Interaction) bool {
	if interaction.Type == 3 {
		action, guildID, ok := discord.ParseButtonCustomID(interaction.Data.CustomID)
		if !ok || guildID != interaction.GuildID {
			return false
		}
		switch action {
		case "playpause", "skip", "stop":
			return true
		default:
			return false
		}
	}
	switch interaction.Data.Name {
	case "ping", "tone":
		return false
	default:
		return true
	}
}

func (manager *Manager) HandleInteraction(interaction *Interaction) (response Response) {
	// Persistence is unavailable when the database failed to initialize
	// (startup continues without persistence). Dispatching such an interaction
	// would initialize the guild player through the nil database and panic, or
	// return an empty deferred acknowledgement. Return a visible synchronous
	// error instead; routes that need neither the database nor the player still
	// run.
	if interactionNeedsPersistence(interaction) && manager.databaseUnavailable() {
		return Response{Type: 4, Data: ResponseData{Content: "Database is not available.", Flags: 64}}
	}

	// Handle Message Component interactions (button clicks) - Type 3
	if interaction.Type == 3 {
		return manager.handleMessageComponent(interaction)
	}

	// Create transaction with cloned hub for scope isolation (breadcrumbs per-command)
	ctx, transaction := sentryhelper.StartCommandTransaction(
		context.Background(),
		interaction.Data.Name,
		interaction.GuildID,
		interaction.Member.User.ID,
	)

	// Carry the guild's free-text tone (if any) into prompt construction. The
	// resolver is lazy: it is invoked only when a reply is actually generated,
	// so commands that never generate text (e.g. /ping) do no tone lookup and
	// cannot be delayed by database contention.
	ctx = gemini.WithToneResolver(ctx, manager.toneResolver(interaction.GuildID))

	// For sync responses (Type: 4), finish transaction when handler returns.
	// For async responses (Type: 5), the goroutine will finish the transaction.
	finishTransaction := true
	defer func() {
		if finishTransaction {
			transaction.Finish()
		}
	}()

	defer func() {
		if err := recover(); err != nil {
			log.Errorf("Panic in command handling: %v", err)
			sentryhelper.CaptureException(ctx, fmt.Errorf("panic in command %s: %v", interaction.Data.Name, err))
			transaction.Status = sentry.SpanStatusInternalError
			response = Response{
				Type: 4,
				Data: ResponseData{
					Content: "An error occurred while processing your command",
					Flags:   64,
				},
			}
		}
	}()

	log.Debugf("Received command: %+v", interaction.Data.Name)

	// Configure scope on the cloned hub (isolated to this command)
	sentryhelper.ConfigureScope(ctx, func(scope *sentry.Scope) {
		scope.SetUser(sentry.User{
			ID:       interaction.Member.User.ID,
			Username: interaction.Member.User.Username,
		})
		scope.SetContext("interaction", map[string]interface{}{
			"name":     interaction.Data.Name,
			"options":  interaction.Data.Options,
			"guild_id": interaction.GuildID,
			"user_id":  interaction.Member.User.ID,
			"username": interaction.Member.User.Username,
		})
	})

	// /volume is routed ahead of the shared player resolution: the durable write
	// can block on SQLite contention, and initializing the guild player first
	// (GetPlayer reads guild settings) would delay the deferred acknowledgement
	// past Discord's 3s window. The worker resolves the player and tracks the
	// channel itself.
	if interaction.Data.Name == "volume" {
		finishTransaction = false // goroutine will finish
		go manager.handleVolume(ctx, transaction, interaction)
		return Response{Type: 5}
	}

	// Always track the last text channel so we can send messages (e.g. radio
	// announcements). Skip when persistence is unavailable: startup permits a nil
	// database, and GetPlayer reads guild settings through it, so initializing
	// the player here would panic before routing. Database-dependent handlers
	// return their own "Database is not available" response instead. Also skip
	// for commands that do not use the player at all (/ping, /tone), so a cold
	// guild interaction never pays the GetPlayer database cost.
	if interaction.GuildID != "" && interaction.ChannelID != "" &&
		interactionNeedsPlayer(interaction) && !manager.databaseUnavailable() {
		if player := manager.getPlayer(interaction.GuildID); player != nil {
			player.SetLastTextChannelID(interaction.ChannelID)
		}
	}

	switch interaction.Data.Name {
	case "ping":
		return manager.handlePing()
	case "help":
		finishTransaction = false // goroutine will finish
		return manager.handleHelp(ctx, transaction, interaction)
	case "queue", "play":
		finishTransaction = false // goroutine will finish
		return manager.handleQueue(ctx, transaction, interaction)
	case "view":
		finishTransaction = false // goroutine will finish
		return manager.handleView(ctx, transaction, interaction)
	case "remove":
		return manager.handleRemove(ctx, interaction)
	case "clear":
		return manager.handleClear(ctx, interaction)
	case "skip":
		finishTransaction = false // goroutine will finish
		return manager.handleSkip(ctx, transaction, interaction)
	case "pause", "stop":
		return manager.handlePause(ctx, interaction)
	case "resume":
		return manager.handleResume(ctx, interaction)
	case "reset":
		finishTransaction = false // goroutine will finish
		return manager.handleReset(ctx, transaction, interaction)
	case "shuffle":
		return manager.handleShuffle(ctx, interaction)
	case "radio":
		return manager.handleRadio(ctx, interaction)
	case "loop":
		return manager.handleLoop(ctx, interaction)
	case "history":
		return manager.handleHistory(interaction)
	case "leaderboard":
		return manager.handleLeaderboard(interaction)
	case "topsongs":
		finishTransaction = false
		go manager.handleTopSongs(ctx, transaction, interaction)
		return Response{Type: 5}

	case "lyrics":
		finishTransaction = false
		go manager.onLyrics(ctx, transaction, interaction)
		return Response{Type: 5}
	case "recommend":
		finishTransaction = false
		go manager.handleRecommend(ctx, transaction, interaction)
		return Response{Type: 5}
	case "request":
		finishTransaction = false
		go manager.handleRequest(ctx, transaction, interaction)
		return Response{Type: 5}
	case "neverplay":
		return manager.handleNeverPlay(interaction)
	case "favorite":
		return manager.handleFavorite(interaction)
	case "favorites":
		// A supplied song_number queues that favorite asynchronously; without
		// it /favorites keeps its existing synchronous listing behavior.
		if index, ok := favoriteQueueOption(interaction); ok {
			finishTransaction = false // goroutine will finish
			go manager.handleQueueFavorite(ctx, transaction, interaction, index)
			// Public deferred response (no ephemeral flag): the follow-up that
			// completes this response inherits the defer's visibility, and
			// handleQueueFavorite sends exactly one public reply per invocation.
			return Response{Type: 5}
		}
		return manager.handleFavorites(interaction)
	case "unfavorite":
		return manager.handleUnfavorite(interaction)
	case "announce":
		return manager.handleAnnounce(ctx, interaction)
	case "voice-demo":
		finishTransaction = false
		go manager.handleVoiceDemo(ctx, transaction, interaction)
		return Response{Type: 5}
	case "voices":
		return manager.handleVoices(interaction)
	case "tone":
		finishTransaction = false
		go manager.handleTone(ctx, transaction, interaction)
		return Response{Type: 5, Data: ResponseData{Flags: 64}}
	case "charts":
		finishTransaction = false
		go manager.handleCharts(ctx, transaction, interaction)
		return Response{Type: 5}
	// case "purge":
	// 	return manager.handlePurge(interaction)
	default:
		return Response{
			Type: 4,
			Data: ResponseData{
				Content: "Sorry, I don't know how to handle this type of interaction",
				Flags:   64,
			},
		}
	}
}

func (manager *Manager) getMemberVoiceState(userId *string, guildId *string) (*discord.VoiceState, error) {
	if manager.GetMemberVoiceStateFunc != nil {
		return manager.GetMemberVoiceStateFunc(userId, guildId)
	}
	return discord.GetMemberVoiceState(userId, guildId)
}

func (manager *Manager) getPlayer(guildID string) *controller.GuildPlayer {
	if manager.playerLookup != nil {
		return manager.playerLookup(guildID)
	}
	if manager.Controller == nil {
		return nil
	}
	return manager.Controller.GetPlayer(guildID)
}

func (manager *Manager) getDB() *database.Database {
	if manager.dbLookup != nil {
		return manager.dbLookup()
	}
	if manager.Controller == nil {
		return nil
	}
	return manager.Controller.GetDB()
}

// databaseUnavailable reports whether persistence is unavailable, honoring the
// dbLookup test seam. A nil controller (no persistence source configured) is
// treated as available so dispatch is not gated, preserving prior behavior.
func (manager *Manager) databaseUnavailable() bool {
	if manager.dbLookup != nil {
		return manager.dbLookup() == nil
	}
	if manager.Controller == nil {
		return false
	}
	return manager.Controller.GetDB() == nil
}

func (manager *Manager) SendRequest(interaction *Interaction, content string, ephemeral bool) {
	payload := map[string]interface{}{
		"content": content,
	}

	if ephemeral {
		payload["flags"] = 64
	}

	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		log.Errorf("Error marshalling payload: %v", err)
		return
	}

	url := "https://discord.com/api/v10/webhooks/" + manager.AppID + "/" + interaction.Token

	if manager.followupSender != nil {
		if err := manager.followupSender(url, jsonPayload); err != nil {
			log.Error("Error sending followup")
		}
		return
	}

	if manager.followupClient != nil {
		req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonPayload))
		if err != nil {
			log.Error("Error building followup request")
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := manager.followupClient.Do(req)
		if err != nil {
			log.Error("Error sending followup")
			return
		}
		defer resp.Body.Close()
		return
	}

	resp, err := http.Post(
		url,
		"application/json",
		bytes.NewBuffer(jsonPayload),
	)
	if err != nil {
		log.Error("Error sending followup")
		return
	}
	defer resp.Body.Close()
}

func (manager *Manager) SendError(interaction *Interaction, content string, ephemeral bool) {
	manager.SendRequest(interaction, content, ephemeral)
}

func (manager *Manager) SendFollowup(ctx context.Context, interaction *Interaction, content string, backupContent string, ephemeral bool) {
	userName := interaction.Member.User.Username
	toSend := backupContent

	// pass in an empty string to skip the AI generation
	if content != "" {
		genText := gemini.GenerateResponse(ctx, "User: "+userName+"\nEvent: "+content)
		if genText != "" {
			toSend = genText
		}
	}
	manager.SendRequest(interaction, toSend, ephemeral)
}

func formatRelativeTime(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		m := int(d.Minutes())
		if m == 1 {
			return "1 min ago"
		}
		return fmt.Sprintf("%d mins ago", m)
	case d < 24*time.Hour:
		h := int(d.Hours())
		if h == 1 {
			return "1 hour ago"
		}
		return fmt.Sprintf("%d hours ago", h)
	default:
		days := int(d.Hours() / 24)
		if days == 1 {
			return "1 day ago"
		}
		return fmt.Sprintf("%d days ago", days)
	}
}

func parseLimitOption(interaction *Interaction) int {
	limit := 10
	for _, opt := range interaction.Data.Options {
		if opt.Name == "limit" {
			if v, err := strconv.Atoi(opt.Value); err == nil && v >= 1 && v <= 25 {
				limit = v
			}
		}
	}
	return limit
}
