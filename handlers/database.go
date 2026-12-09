package handlers

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	sentry "github.com/getsentry/sentry-go"
	log "github.com/sirupsen/logrus"

	"beatbot/config"
	"beatbot/controller"
	"beatbot/database"
	"beatbot/discord"
	"beatbot/gemini"
	"beatbot/sentryhelper"
	"beatbot/youtube"
)

// admissionLocks serializes blocklist writes with favorites admission per guild.
// handleNeverPlay takes the guild's lock around its check + BlockVideo write and
// handleQueueFavorite takes it around its recheck + enqueue, so a /neverplay
// block cannot commit between the admission recheck and the enqueue. Keyed by
// guild ID; the process serves one bot instance.
// admissionLock serializes blocklist writes with favorites admission for one
// guild. It reports every acquisition and release to its observer, which is set
// once at creation from the owning Manager (nil in production) and immutable
// afterwards, so it cannot be installed/restored against another goroutine.
//
// The callbacks are panic-safe: a panicking acquire observer releases the mutex
// before the panic propagates, and the release path defers the raw unlock before
// invoking the release observer.
type admissionLock struct {
	guildID  string
	observer func(event, guildID string)
	mu       sync.Mutex
}

func (l *admissionLock) Lock() {
	l.mu.Lock()
	// Until Lock returns, this call owns the unlock: a panic or runtime.Goexit
	// in the acquire observer must not strand the mutex. The completion flag is
	// set only on a normal return, so the deferred unlock runs on either path.
	handedOff := false
	defer func() {
		if !handedOff {
			l.mu.Unlock()
		}
	}()
	if l.observer != nil {
		l.observer("acquire", l.guildID)
	}
	handedOff = true
}

func (l *admissionLock) Unlock() {
	// The raw unlock is deferred before the release observer, so a panic or
	// runtime.Goexit in the observer still releases the mutex.
	defer l.mu.Unlock()
	if l.observer != nil {
		l.observer("release", l.guildID)
	}
}

func (manager *Manager) guildAdmissionLock(guildID string) *admissionLock {
	manager.admissionLocksMu.Lock()
	defer manager.admissionLocksMu.Unlock()
	if manager.admissionLocks == nil {
		manager.admissionLocks = make(map[string]*admissionLock)
	}
	lock, ok := manager.admissionLocks[guildID]
	if !ok {
		lock = &admissionLock{guildID: guildID, observer: manager.admissionLockObserver}
		manager.admissionLocks[guildID] = lock
	}
	return lock
}

// withGuildAdmissionLock runs fn while holding the guild's admission lock. The
// deferred unlock releases the lock even if fn panics, so a recovered panic
// cannot permanently lock out the guild. Callers must keep replies, network
// work and skip logic outside fn.
func (manager *Manager) withGuildAdmissionLock(guildID string, fn func()) {
	lock := manager.guildAdmissionLock(guildID)
	lock.Lock()
	defer lock.Unlock()
	fn()
}

func (manager *Manager) handleHistory(interaction *Interaction) Response {
	db := manager.Controller.GetDB()
	if db == nil {
		return Response{Type: 4, Data: ResponseData{Content: "Database is not available.", Flags: 64}}
	}

	limit := parseLimitOption(interaction)
	records, err := db.GetHistory(interaction.GuildID, limit)
	if err != nil {
		log.Errorf("Error fetching history: %v", err)
		return Response{Type: 4, Data: ResponseData{Content: "Failed to fetch history.", Flags: 64}}
	}

	if len(records) == 0 {
		return Response{Type: 4, Data: ResponseData{Content: "🎵 No songs played yet!"}}
	}

	var sb strings.Builder
	sb.WriteString("🎵 **Recently Played**\n\n")
	for i, r := range records {
		requester := r.RequestedByUsername
		if requester == "" {
			// Try to fetch username from cache or Discord API
			if r.RequestedByUserID != "" {
				requester = db.GetOrFetchUsername(interaction.GuildID, r.RequestedByUserID)
			} else {
				requester = "Unknown"
			}
		}
		sb.WriteString(fmt.Sprintf("**%d.** %s\n　　↳ requested by **%s** · %s\n", i+1, r.Title, requester, formatRelativeTime(r.PlayedAt)))
	}

	content := sb.String()
	if len(content) > 1900 {
		content = content[:1900]
		if idx := strings.LastIndex(content, "\n"); idx > 0 {
			content = content[:idx]
		}
		content += "\n..."
	}

	return Response{Type: 4, Data: ResponseData{Content: content}}
}

func (manager *Manager) handleLeaderboard(interaction *Interaction) Response {
	db := manager.Controller.GetDB()
	if db == nil {
		return Response{Type: 4, Data: ResponseData{Content: "Database is not available.", Flags: 64}}
	}

	limit := parseLimitOption(interaction)
	records, err := db.GetMostPlayed(interaction.GuildID, limit)
	if err != nil {
		log.Errorf("Error fetching leaderboard: %v", err)
		return Response{Type: 4, Data: ResponseData{Content: "Failed to fetch leaderboard.", Flags: 64}}
	}

	if len(records) == 0 {
		return Response{Type: 4, Data: ResponseData{Content: "🏆 No songs played yet!"}}
	}

	medals := []string{"🥇", "🥈", "🥉"}
	var sb strings.Builder
	sb.WriteString("🏆 **Most Played Songs**\n\n")
	for i, r := range records {
		prefix := fmt.Sprintf("**%d.**", i+1)
		if i < 3 {
			prefix = medals[i]
		}
		plays := "play"
		if r.PlayCount != 1 {
			plays = "plays"
		}
		sb.WriteString(fmt.Sprintf("%s %s\n　　↳ **%d** %s · last played %s\n", prefix, r.Title, r.PlayCount, plays, formatRelativeTime(r.LastPlayed)))
	}

	content := sb.String()
	if len(content) > 1900 {
		content = content[:1900]
		if idx := strings.LastIndex(content, "\n"); idx > 0 {
			content = content[:idx]
		}
		content += "\n..."
	}

	return Response{Type: 4, Data: ResponseData{Content: content}}
}

func (manager *Manager) handleNeverPlay(interaction *Interaction) Response {
	db := manager.getDB()
	if db == nil {
		return Response{Type: 4, Data: ResponseData{Content: "Database is not available.", Flags: 64}}
	}

	player := manager.getPlayer(interaction.GuildID)
	currentItem := player.GetCurrentItem()
	if currentItem == nil {
		return Response{Type: 4, Data: ResponseData{Content: "Nothing is currently playing.", Flags: 64}}
	}

	video := currentItem.Video
	videoURL := "https://www.youtube.com/watch?v=" + video.VideoID

	// Serialize the check + block write with favorites admission so a concurrent
	// /favorites enqueue cannot interleave between its recheck and insert (see
	// guildAdmissionLock). The scoped lock releases on panic; replies stay below.
	var (
		alreadyBlocked bool
		blockErr       error
	)
	manager.withGuildAdmissionLock(interaction.GuildID, func() {
		alreadyBlocked = db.IsVideoBlocked(interaction.GuildID, video.VideoID)
		if !alreadyBlocked {
			blockErr = manager.writeBlock(db, interaction.GuildID, video.VideoID, video.Title, videoURL)
		}
	})

	if alreadyBlocked {
		return Response{Type: 4, Data: ResponseData{
			Content: fmt.Sprintf("**%s** is already on the never-play list.", video.Title),
			Flags:   64,
		}}
	}

	if blockErr != nil {
		log.Errorf("Error blocking video: %v", blockErr)
		return Response{Type: 4, Data: ResponseData{Content: "Failed to block song. Try again.", Flags: 64}}
	}

	// Only skip if the blocked song is still the active one; a natural end between
	// the DB write and goroutine scheduling would otherwise kill the next innocent song.
	blockedID := video.VideoID
	go func() {
		if item := player.GetCurrentItem(); item != nil && item.Video.VideoID == blockedID {
			player.Skip()
		}
	}()

	return Response{Type: 4, Data: ResponseData{
		Content: fmt.Sprintf("🚫 **%s** has been blocked and will never play again.", video.Title),
		Flags:   64,
	}}
}

// filterBlocked removes any videos whose IDs are on the guild's never-play list.
// Returns the original slice unchanged if the DB is unavailable or has no blocks.
func (manager *Manager) filterBlocked(guildID string, videos []youtube.VideoResponse) []youtube.VideoResponse {
	db := manager.Controller.GetDB()
	if db == nil {
		return videos
	}
	blocked, err := db.GetBlockedVideoIDs(guildID)
	if err != nil {
		log.Warnf("filterBlocked: failed to fetch blocked video IDs for guild %s, returning unfiltered: %v", guildID, err)
		return videos
	}
	if len(blocked) == 0 {
		return videos
	}
	out := videos[:0]
	for _, v := range videos {
		if !blocked[v.VideoID] {
			out = append(out, v)
		}
	}
	return out
}

func (manager *Manager) handleFavorite(interaction *Interaction) Response {
	db := manager.Controller.GetDB()
	if db == nil {
		return Response{Type: 4, Data: ResponseData{Content: "Database is not available.", Flags: 64}}
	}

	player := manager.Controller.GetPlayer(interaction.GuildID)
	// Capture both atomically-safe snapshots before using either.
	currentSong := player.GetCurrentSong()
	currentItem := player.GetCurrentItem()
	if currentSong == nil || currentItem == nil {
		return Response{Type: 4, Data: ResponseData{Content: "Nothing is currently playing.", Flags: 64}}
	}

	userID := interaction.Member.User.ID
	song := currentItem

	if db.IsFavorite(userID, interaction.GuildID, song.Video.VideoID) {
		return Response{Type: 4, Data: ResponseData{
			Content: fmt.Sprintf("**%s** is already in your favorites.", song.Video.Title),
			Flags:   64,
		}}
	}

	videoURL := "https://www.youtube.com/watch?v=" + song.Video.VideoID
	if err := db.AddFavorite(userID, interaction.GuildID, song.Video.VideoID, song.Video.Title, videoURL); err != nil {
		log.Errorf("Error adding favorite: %v", err)
		return Response{Type: 4, Data: ResponseData{Content: "Failed to save favorite. Try again.", Flags: 64}}
	}

	return Response{Type: 4, Data: ResponseData{
		Content: fmt.Sprintf("❤️ Added **%s** to your favorites.", song.Video.Title),
		Flags:   64,
	}}
}

func (manager *Manager) handleFavorites(interaction *Interaction) Response {
	db := manager.getDB()
	if db == nil {
		return Response{Type: 4, Data: ResponseData{Content: "Database is not available.", Flags: 64}}
	}

	userID := interaction.Member.User.ID
	records, err := db.GetFavorites(userID, interaction.GuildID, 25)
	if err != nil {
		log.Errorf("Error fetching favorites: %v", err)
		return Response{Type: 4, Data: ResponseData{Content: "Failed to fetch favorites.", Flags: 64}}
	}

	if len(records) == 0 {
		return Response{Type: 4, Data: ResponseData{
			Content: "You haven't saved any favorites yet. Use `/favorite` while a song is playing!",
			Flags:   64,
		}}
	}

	var sb strings.Builder
	sb.WriteString("❤️ **Your Favorites**\n\n")
	for i, r := range records {
		sb.WriteString(fmt.Sprintf("`%d.` [%s](%s)\n", i+1, r.Title, r.URL))
	}

	return Response{Type: 4, Data: ResponseData{Content: sb.String()}}
}

// favoriteIndexLimit caps how many favorites a song_number can address. It
// matches the 25-item limit already used by /favorites and /unfavorite.
const favoriteIndexLimit = 25

// favoriteQueueOption extracts the optional 1-based favorite index from the
// /favorites song_number option. The boolean reports whether the option was
// supplied at all; an unparseable value is returned as index 0 so the caller
// can surface the same out-of-range error as /unfavorite.
func favoriteQueueOption(interaction *Interaction) (int, bool) {
	for _, opt := range interaction.Data.Options {
		if opt.Name == "song_number" {
			n, err := strconv.Atoi(opt.Value)
			if err != nil {
				return 0, true
			}
			return n, true
		}
	}
	return 0, false
}

// lookupBlockedVideoIDs returns a guild's blocked video IDs, using the
// blockedVideoLookup seam when set (tests) and the database otherwise.
func (manager *Manager) lookupBlockedVideoIDs(db *database.Database, guildID string) (map[string]bool, error) {
	if manager.blockedVideoLookup != nil {
		return manager.blockedVideoLookup(guildID)
	}
	return db.GetBlockedVideoIDs(guildID)
}

// writeBlock writes a never-play block, using the blockVideoWrite seam when set
// (tests) and the database otherwise. The seam lets tests assert admission lock
// ownership at the actual write.
func (manager *Manager) writeBlock(db *database.Database, guildID, videoID, title, url string) error {
	if manager.blockVideoWrite != nil {
		return manager.blockVideoWrite(guildID, videoID, title, url)
	}
	return db.BlockVideo(guildID, videoID, title, url)
}

// resolveQueueAdmission resolves the requester's voice readiness via the lifecycle API,
// using the prepareQueueAdmission seam when set (tests) and player.PrepareQueueAdmission
// otherwise. PROVISIONAL: tracks the unapproved lifecycle acceptance API.
func (manager *Manager) resolveQueueAdmission(player *controller.GuildPlayer, userID string) (controller.QueueAdmissionToken, error) {
	if manager.prepareQueueAdmission != nil {
		return manager.prepareQueueAdmission(player, userID)
	}
	return player.PrepareQueueAdmission(userID)
}

// enqueueWithAdmission inserts a token-bound item and reports its acceptance,
// using the addWithAdmission seam when set (tests) and player.AddWithAdmission
// otherwise. PROVISIONAL, as above.
func (manager *Manager) enqueueWithAdmission(ctx context.Context, player *controller.GuildPlayer, token controller.QueueAdmissionToken, video youtube.VideoResponse, userID, interactionToken, appID string, fallbacks []youtube.VideoResponse) controller.EnqueueResult {
	if manager.addWithAdmission != nil {
		return manager.addWithAdmission(ctx, player, token, video, userID, interactionToken, appID, fallbacks)
	}
	return player.AddWithAdmission(ctx, token, video, userID, interactionToken, appID, fallbacks)
}

// handleQueueFavorite queues a single saved favorite selected by its 1-based
// index in the user's /favorites list. It re-resolves the current video
// metadata instead of trusting the stored title/URL, refuses guild-blocked
// videos, and honors the same voice-channel preconditions as the normal
// /queue flow. It runs asynchronously (deferred interaction) so the YouTube
// lookup and voice join never blow Discord's 3s response limit.
func (manager *Manager) handleQueueFavorite(ctx context.Context, transaction *sentry.Span, interaction *Interaction, index int) {
	defer func() {
		if err := recover(); err != nil {
			sentryhelper.CaptureException(ctx, fmt.Errorf("panic in handleQueueFavorite: %v", err))
			transaction.Status = sentry.SpanStatusInternalError
		}
		transaction.Finish()
	}()

	// Visibility: the /favorites song_number route defers (Type 5) without the
	// ephemeral flag. The follow-up that completes the original response inherits
	// the defer's visibility (public) under Discord's current behavior, so the
	// single reply this handler sends is public regardless of its own flag. Every
	// reply below requests ephemeral=false to match, and to stay correct if the
	// defer is later completed differently: only completion of the original
	// response inherits the defer's visibility, and later independent follow-ups
	// may set their own (Discord recommends PATCH @original to complete the defer).
	db := manager.getDB()
	if db == nil {
		manager.SendError(interaction, "Database is not available.", false)
		return
	}

	userID := interaction.Member.User.ID
	records, err := db.GetFavorites(userID, interaction.GuildID, favoriteIndexLimit)
	if err != nil {
		log.Errorf("Error fetching favorites for queue: %v", err)
		sentryhelper.CaptureException(ctx, err)
		manager.SendError(interaction, "Failed to fetch favorites.", false)
		return
	}

	if index < 1 || index > len(records) {
		// Same wording as /unfavorite's out-of-range path.
		manager.SendError(interaction, "That number isn't in your favorites list.", false)
		return
	}

	videoID := records[index-1].VideoID
	if videoID == "" {
		manager.SendError(interaction, "That favorite has no video reference. Try saving it again while it plays.", false)
		return
	}

	// Refresh metadata: the stored title/URL may be stale or the video removed.
	// Public, to match the public deferred /favorites route.
	videoResponse, ok := manager.fetchYouTubeVideoOrRespond(ctx, interaction, videoID, false)
	if !ok {
		return
	}

	// Fail closed: if the blocked list cannot be read we must not risk playing a
	// blocked video, so surface the failure instead of assuming unblocked. The
	// blockedVideoLookup seam lets tests force this failure without a raw DB hook.
	blocked, err := manager.lookupBlockedVideoIDs(db, interaction.GuildID)
	if err != nil {
		log.Errorf("Error checking blocked videos: %v", err)
		sentryhelper.CaptureException(ctx, err)
		manager.SendError(interaction, "Couldn't verify the blocked-song list right now. Please try again shortly.", false)
		return
	}
	if blocked[videoResponse.VideoID] {
		manager.SendFollowup(ctx, interaction, "", fmt.Sprintf("**%s** is blocked from playing.", videoResponse.Title), false)
		return
	}

	// Voice readiness comes from the lifecycle API: PrepareQueueAdmission fetches the
	// user's current voice state and performs the join/move decision, so the
	// handler does not duplicate GetMemberVoiceState/ShouldJoinVoice. PROVISIONAL:
	// this tracks the unapproved lifecycle acceptance API.
	player := manager.getPlayer(interaction.GuildID)
	if player == nil {
		// GetPlayer returns nil when the audio player fails to initialize (e.g.
		// opus encoder init). Handle it explicitly: this runs in a deferred
		// interaction, so a panic here would finish with no reply.
		log.Errorf("player initialization failed for guild %s", interaction.GuildID)
		sentryhelper.CaptureException(ctx, fmt.Errorf("GetPlayer returned nil for guild %s", interaction.GuildID))
		manager.SendError(interaction, "Couldn't prepare the player right now. Please try again.", false)
		return
	}
	token, err := manager.resolveQueueAdmission(player, userID)
	if err != nil {
		switch {
		case errors.Is(err, controller.ErrUserNotInVoiceChannel):
			// Empty content: skip AI generation so the deterministic copy is sent.
			manager.SendFollowup(ctx, interaction, "", "Join a voice channel first! 🎤", false)
		case errors.Is(err, controller.ErrVoiceResetInProgress):
			manager.SendFollowup(ctx, interaction, "", "The player is resetting; please try again in a moment.", false)
		case errors.Is(err, controller.ErrVoiceBusyInOtherChannel):
			manager.SendFollowup(ctx, interaction, "", "The player is busy right now. Please try again.", false)
		case errors.Is(err, controller.ErrVoiceTransitionInProgress),
			errors.Is(err, controller.ErrVoiceLifecycleChanged):
			// A transition may be an idle lease/teardown, not a connection change;
			// keep the retry copy neutral about the cause.
			manager.SendFollowup(ctx, interaction, "", "The player's state changed before this track could be queued. Please try again.", false)
		default:
			// Unexpected readiness failure: log/capture details but return stable
			// public copy (no raw upstream error text).
			log.Errorf("Error preparing voice readiness: %v", err)
			sentryhelper.CaptureException(ctx, err)
			manager.SendError(interaction, "Couldn't prepare the voice connection right now. Please try again.", false)
		}
		return
	}

	// Revalidate and enqueue under the guild admission lock: a concurrent
	// /neverplay block may have been committed during voice preparation above,
	// so re-check the blocklist immediately before the token-bound insert (fail
	// closed on a read error). All replies stay outside the lock; acceptance is
	// reported by the controller and is the sole success criterion.
	var (
		admissionBlocked bool
		admissionErr     error
		result           controller.EnqueueResult
	)
	manager.withGuildAdmissionLock(interaction.GuildID, func() {
		blocked, lookupErr := manager.lookupBlockedVideoIDs(db, interaction.GuildID)
		if lookupErr != nil {
			admissionErr = lookupErr
			return
		}
		if blocked[videoResponse.VideoID] {
			admissionBlocked = true
			return
		}
		result = manager.enqueueWithAdmission(ctx, player, token, videoResponse, userID, interaction.Token, manager.AppID, nil)
	})

	if admissionErr != nil {
		log.Errorf("Error re-checking blocked videos: %v", admissionErr)
		sentryhelper.CaptureException(ctx, admissionErr)
		manager.SendError(interaction, "Couldn't verify the blocked-song list right now. Please try again shortly.", false)
		return
	}
	if admissionBlocked {
		manager.SendFollowup(ctx, interaction, "", fmt.Sprintf("**%s** is blocked from playing.", videoResponse.Title), false)
		return
	}
	if !result.Accepted {
		switch result.Rejection {
		case controller.EnqueueRejectedResetInProgress:
			manager.SendFollowup(ctx, interaction, "", "The player is resetting; please try again in a moment.", false)
		case controller.EnqueueRejectedStaleAdmission:
			// Stale admission may be an idle lease/teardown, not a connection
			// change; keep the retry copy neutral about the cause.
			manager.SendFollowup(ctx, interaction, "", "The player's state changed before this track could be queued. Please try again.", false)
		default:
			manager.SendFollowup(ctx, interaction, "", "Couldn't queue that from your favorites. Please try again.", false)
		}
		return
	}

	// Accepted by the controller at insertion. Deterministic confirmation (no
	// AI); do not promise persistence, a later Reset may still clear the item.
	manager.SendFollowup(ctx, interaction, "", fmt.Sprintf("🎵 Queued **%s** from your favorites.", videoResponse.Title), false)
}

func (manager *Manager) handleUnfavorite(interaction *Interaction) Response {
	db := manager.Controller.GetDB()
	if db == nil {
		return Response{Type: 4, Data: ResponseData{Content: "Database is not available.", Flags: 64}}
	}

	userID := interaction.Member.User.ID

	var songNumber int
	for _, opt := range interaction.Data.Options {
		if opt.Name == "song_number" {
			n, err := strconv.Atoi(opt.Value)
			if err != nil || n < 1 {
				return Response{Type: 4, Data: ResponseData{Content: "Invalid song number.", Flags: 64}}
			}
			songNumber = n
			break
		}
	}
	if songNumber == 0 {
		return Response{Type: 4, Data: ResponseData{Content: "Please provide a song number from `/favorites`.", Flags: 64}}
	}

	title, err := db.RemoveFavoriteByIndex(userID, interaction.GuildID, songNumber)
	if err != nil {
		return Response{Type: 4, Data: ResponseData{Content: "That number isn't in your favorites list.", Flags: 64}}
	}

	return Response{Type: 4, Data: ResponseData{
		Content: fmt.Sprintf("Removed **%s** from your favorites.", title),
		Flags:   64,
	}}
}

func (manager *Manager) handleRecommend(ctx context.Context, transaction *sentry.Span, interaction *Interaction) {
	defer func() {
		if err := recover(); err != nil {
			sentryhelper.CaptureException(ctx, fmt.Errorf("panic in handleRecommend: %v", err))
			transaction.Status = sentry.SpanStatusInternalError
		}
		transaction.Finish()
	}()

	if !config.Config.Gemini.Enabled {
		manager.SendFollowup(ctx, interaction, "", "AI recommendations require Gemini to be enabled.", true)
		return
	}

	db := manager.Controller.GetDB()
	if db == nil {
		manager.SendFollowup(ctx, interaction, "", "No database available. Play some songs first to build listening history!", true)
		return
	}

	history, err := db.GetHistory(interaction.GuildID, 10)
	if err != nil {
		log.Errorf("Error fetching history for recommend: %v", err)
		sentryhelper.CaptureException(ctx, err)
		manager.SendFollowup(ctx, interaction, "", "Failed to fetch listening history.", true)
		return
	}

	log.Infof("Recommend: fetched %d history records for guild %s", len(history), interaction.GuildID)

	if len(history) < 3 {
		manager.SendFollowup(ctx, interaction, "", "Need at least 3 songs in history to make a smart recommendation. Play some more first! 🎵", true)
		return
	}

	var songTitles []string
	historyVideoIDs := make(map[string]bool)
	for _, r := range history {
		songTitles = append(songTitles, r.Title)
		if r.VideoID != "" {
			historyVideoIDs[r.VideoID] = true
		}
	}

	// Merge never-play blocked videos so they are excluded from recommendation picks.
	if blocked, err := db.GetBlockedVideoIDs(interaction.GuildID); err == nil {
		for id := range blocked {
			historyVideoIDs[id] = true
		}
	}

	query := gemini.GenerateSongRecommendation(ctx, songTitles)
	if query == "" {
		log.Warnf("Recommend: Gemini returned empty query despite %d history records for guild %s", len(history), interaction.GuildID)
		manager.SendFollowup(ctx, interaction, "", "Couldn't generate a recommendation right now. Try again in a moment! 🤖", true)
		return
	}

	log.Infof("Recommend: Gemini query='%s' for guild %s", query, interaction.GuildID)

	// Voice check like in other handlers
	voiceState, err := discord.GetMemberVoiceState(&interaction.Member.User.ID, &interaction.GuildID)
	if err != nil {
		log.Errorf("Error getting voice state: %v", err)
		sentryhelper.CaptureException(ctx, err)
		manager.SendError(interaction, "Error getting voice state: "+err.Error(), true)
		return
	}

	if voiceState == nil {
		manager.SendFollowup(ctx, interaction, "user not in voice channel", "Join a voice channel first! 🎤", true)
		return
	}

	player := manager.Controller.GetPlayer(interaction.GuildID)

	if player.ShouldJoinVoice(voiceState.ChannelID) {
		err := player.JoinVoiceChannel(interaction.Member.User.ID)
		if err != nil {
			errStr := err.Error()
			if errStr == "voice state not found" {
				manager.SendFollowup(ctx, interaction, "", "You gotta join a voice channel first!", true)
				return
			}
			sentryhelper.CaptureException(ctx, err)
			manager.SendError(interaction, "Error joining voice channel: "+errStr, true)
			return
		}
	}

	// Search YouTube
	videos := youtube.Query(ctx, query)
	log.Infof("Recommend: YouTube returned %d results for query='%s' guild=%s", len(videos), query, interaction.GuildID)
	if len(videos) == 0 {
		manager.SendFollowup(ctx, interaction, "", "No suitable tracks found for this recommendation. Try again soon! 🔍", true)
		return
	}

	// Pick first result not already in history
	var video youtube.VideoResponse
	picked := false
	for _, v := range videos {
		if !historyVideoIDs[v.VideoID] {
			video = v
			picked = true
			break
		}
	}
	if !picked {
		// All results are in history — just take the top result rather than failing
		log.Warnf("Recommend: all YouTube results already in history, using top result anyway for guild %s", interaction.GuildID)
		video = videos[0]
	}
	log.Debugf("Recommend selected video: %s (ID: %s)", video.Title, video.VideoID)

	// Determine if first song
	firstSongQueued := player.IsEmpty() && !player.Player.IsPlaying() && player.GetCurrentSong() == nil

	var backupMsg string
	if firstSongQueued {
		backupMsg = fmt.Sprintf("🎵 **Now spinning** your AI DJ pick: **%s**\\n\\n(First song - give it a sec to load!)", video.Title)
	} else {
		backupMsg = fmt.Sprintf("🎵 **Queued up** the AI DJ recommendation: **%s**\\n\\nGood vibes incoming! ✨", video.Title)
	}

	// Queue it
	player.Add(ctx, video, interaction.Member.User.ID, interaction.Token, manager.AppID, nil)

	// DJ personality response
	aiPrompt := fmt.Sprintf(`User %s used /recommend.

AI DJ queued **%s** based on recent listening history.

Announce it like a cool DJ - excited, conversational, with music nerd vibe.`,
		interaction.Member.User.Username, video.Title)

	manager.SendFollowup(ctx, interaction, aiPrompt, backupMsg, false)
}
