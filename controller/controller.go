package controller

import (
	"beatbot/audio"
	"beatbot/config"
	"beatbot/database"
	"beatbot/deezer"
	"beatbot/diagnostics"
	"beatbot/discord"
	"beatbot/gemini"
	"beatbot/sentryhelper"
	"beatbot/spotify"
	"beatbot/tts"
	"beatbot/youtube"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sentry "github.com/getsentry/sentry-go"
	log "github.com/sirupsen/logrus"

	"github.com/bwmarrin/discordgo"
	spotifyclient "github.com/zmb3/spotify/v2"
)

type QueueEventType string

const (
	EventAdd   QueueEventType = "add"
	EventSkip  QueueEventType = "skip"
	EventClear QueueEventType = "clear"
)

type QueueEvent struct {
	Type QueueEventType
	Item *GuildQueueItem
}

// QueueAdmissionToken binds queue admission to one controller-owned voice
// lifecycle snapshot. It records the channel decision and controller
// connection object associated with the request; it does not certify a
// Discord transport handshake or ongoing transport readiness. Its fields are
// private so callers can only obtain it through PrepareQueueAdmission.
type QueueAdmissionToken struct {
	owner              *GuildPlayer
	guildID            string
	userID             string
	channelID          string
	requestedChannelID string
	generation         uint64
	playbackEpoch      uint64
	connection         *discordgo.VoiceConnection
}

// VoiceReadinessToken is retained for source compatibility. It represents an
// app-owned queue admission snapshot and does not prove SDK transport
// readiness.
//
// Deprecated: use QueueAdmissionToken.
type VoiceReadinessToken = QueueAdmissionToken

type EnqueueRejection string

const (
	EnqueueRejectedResetInProgress EnqueueRejection = "reset_in_progress"
	EnqueueRejectedStaleAdmission  EnqueueRejection = "stale_queue_admission"
	// Deprecated: use EnqueueRejectedStaleAdmission.
	EnqueueRejectedStaleReadiness EnqueueRejection = EnqueueRejectedStaleAdmission
)

var (
	ErrVoiceResetInProgress      = errors.New("player reset is in progress")
	ErrVoiceLifecycleChanged     = errors.New("voice lifecycle changed while preparing playback")
	ErrVoiceTransitionInProgress = errors.New("voice connection transition is in progress")
	ErrVoiceBusyInOtherChannel   = errors.New("player is active in another voice channel")
	ErrUserNotInVoiceChannel     = errors.New("user is not connected to a voice channel")
)

// EnqueueResult reports whether a token-bound item was inserted into the
// queue. Acceptance is linearized at insertion; a later Reset may clear it.
type EnqueueResult struct {
	Accepted  bool
	Rejection EnqueueRejection
}

type voiceOperation struct {
	done chan struct{}
}

// SongHistoryEntry stores metadata about a played song for radio mode
type SongHistoryEntry struct {
	VideoID     string
	Title       string
	ChannelName string
	SpotifyID   string // optional, populated if queued via Spotify
}

// SongHistory is a ring buffer of recently played songs
type SongHistory struct {
	entries []SongHistoryEntry
	size    int
	mu      sync.Mutex
}

func NewSongHistory(size int) *SongHistory {
	return &SongHistory{
		entries: make([]SongHistoryEntry, 0, size),
		size:    size,
	}
}

func (h *SongHistory) Add(entry SongHistoryEntry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.entries) >= h.size {
		h.entries = h.entries[1:]
	}
	h.entries = append(h.entries, entry)
}

func (h *SongHistory) GetRecent(n int) []SongHistoryEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n > len(h.entries) {
		n = len(h.entries)
	}
	// Return last n entries (most recent)
	start := len(h.entries) - n
	result := make([]SongHistoryEntry, n)
	copy(result, h.entries[start:])
	return result
}

func (h *SongHistory) GetAllVideoIDs() map[string]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := make(map[string]bool, len(h.entries))
	for _, e := range h.entries {
		ids[e.VideoID] = true
	}
	return ids
}

func (h *SongHistory) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.entries)
}

type GuildPlayer struct {
	Discord                    *discordgo.Session
	DB                         *database.Database
	GuildID                    string
	playbackState              *PlaybackState
	Queue                      *GuildQueue
	VoiceChannelMutex          sync.RWMutex
	VoiceChannelID             *string
	VoiceJoinedAt              *time.Time
	VoiceConnection            *discordgo.VoiceConnection
	reconnectAttempts          int
	maxReconnectAttempts       int
	voiceMonitorStop           chan struct{}
	speakingSequence           atomic.Uint64
	speakingSendMu             sync.Mutex // orders network effects without holding playbackEventsMu
	nowPlayingUpdatesMu        sync.Mutex
	playbackEventsMu           sync.Mutex // serializes event acceptance with recovery invalidation
	playbackEpoch              atomic.Uint64
	activePlaybackInvocationID uint64    // protected by playbackEventsMu; fences late player events
	playbackListenerOnce       sync.Once // one notification consumer for this process-lifetime guild player
	playbackRecovering         atomic.Bool
	playbackLoadsMu            sync.Mutex // epoch context and exact load-request identities
	playbackEpochCtx           context.Context
	playbackEpochCancel        context.CancelFunc
	playbackLoadSequence       uint64
	playbackLoads              map[uint64]*GuildQueueItem
	playbackItemLoads          map[*GuildQueueItem]uint64
	idleAdvanceItem            *GuildQueueItem // playbackEventsMu; failure-driven continuation
	idleAdvanceEpoch           uint64
	activePlaybackData         *audio.LoadResult
	voiceLifecycleMu           sync.Mutex // protects monitor ownership and recovery admission/retries
	voiceRecoveryCtx           context.Context
	voiceRecoveryCancel        context.CancelFunc
	voiceRecoveryActive        bool
	voiceRecoveryEnabled       bool
	resetInProgress            bool            // protected by voiceLifecycleMu; closes readiness admission during Reset
	resetDone                  chan struct{}   // protected by voiceLifecycleMu; serializes Reset without holding a mutex across I/O
	voiceOperation             *voiceOperation // protected by voiceLifecycleMu; serializes Discord join/leave I/O without a mutex across I/O
	// voiceLifecycleGeneration changes whenever teardown or a user-directed join
	// supersedes the current voice lifecycle. It lets network work finish without
	// holding VoiceChannelMutex while preventing a stale result from publishing.
	voiceLifecycleGeneration uint64
	voiceRecoveryJoining     context.Context
	// The following hooks are intentionally narrow test seams. Production leaves
	// them nil and uses the Discord client directly.
	voiceSpeaking             func(*discordgo.VoiceConnection, bool) error
	userVoiceState            func(userID, guildID string) (*discord.VoiceState, error)
	userVoiceJoin             func(channelID string) (*discordgo.VoiceConnection, error)
	nowPlayingSend            func(string, string, *discordgo.MessageEmbed) (*discordgo.Message, error)
	voiceRecoveryBeforeDetach func()
	voiceRecoveryJoin         func(channelID string) (*discordgo.VoiceConnection, error)
	voiceRecoveryDisconnect   func(*discordgo.VoiceConnection) error
	voiceRecoveryMessage      func(string)
	idleCheckInterval         time.Duration // zero uses the production one-minute interval
	afterIdleEmptyCheck       func()        // test barrier after the locked idle recheck, while voiceOperation is owned
	streamResolver            func(context.Context, youtube.VideoResponse) (*youtube.YoutubeStream, error)
	Loader                    *audio.Loader
	Player                    *audio.Player
	LastActivityAt            time.Time
	activityMu                sync.RWMutex // protects LastActivityAt across handlers and idle cleanup
	LastTextChannelID         string
	lastTextChannelMu         sync.RWMutex                   // protects LastTextChannelID
	updateMessage             func(*discord.FollowUpRequest) // test seam for handleAdd followups
	idleCheckStop             chan struct{}
	queueListenerStop         chan struct{}
	playbackListenerStop      chan struct{} // test teardown; production lifetime follows the owning GuildPlayer
	playbackListenerDone      chan struct{}
	loadListenerOnce          sync.Once
	loadEventReceived         func(audio.PlaybackNotification) // test seam after dequeue and before event acceptance
	playbackEventReceived     func(audio.PlaybackNotification) // test seam before event acceptance
	playbackEventProcessed    func(audio.PlaybackNotification) // test seam after event acceptance
	resetFollowup             func(*GuildQueueItemInteraction, string)
	loadListenerStop          chan struct{}
	loadListenerDone          chan struct{}
	// loadRetryDispatch launches a load-retry follow-up task. The nil default is
	// exactly `go fn()`; tests set it to register and join the work. It is
	// always called outside playbackEventsMu so a hook never runs under a lock.
	loadRetryDispatch func(func())
	// loadFollowupDispatch delivers a load-listener followup. The nil default is
	// exactly `go discord.SendFollowup(req)`; tests set it to capture requests.
	// It is always called outside playbackEventsMu so a hook never runs under a lock.
	loadFollowupDispatch   func(*discord.FollowUpRequest)
	ttsWatcherStop         chan struct{}
	RadioEnabled           bool
	RadioTheme             string // user-provided vibe for radio picks, empty = history-based
	RadioGenre             string // user-provided genre for radio picks, empty = not genre mode
	RadioArtistName        string // resolved Deezer artist name for artist radio mode
	RadioArtistID          int    // resolved Deezer artist ID for artist radio mode
	radioMutex             sync.Mutex
	radioCandidatePool     []deezer.Track // buffered Deezer tracks for genre/artist radio modes
	radioCandidatesMu      sync.Mutex
	radioQueueing          sync.Mutex // held while queueRadioSong is in-flight, prevents double-queue
	radioStartAnnouncement *audio.TTSPlayback
	radioStartMu           sync.Mutex
	radioStartGen          int64
	SongHistory            *SongHistory

	CurrentItem      *GuildQueueItem
	currentItemMutex sync.RWMutex
	LoopEnabled      bool
	loopMutex        sync.RWMutex

	// Voice DJ announcement settings (persisted via guild_settings)
	AnnounceEnabled bool
	AnnounceVoice   string
	announceMu      sync.RWMutex // protects AnnounceEnabled + AnnounceVoice (read by TTS watcher goroutine, written by command handlers)

	// Now-playing card tracking
	NowPlayingMessageID   *string
	NowPlayingChannelID   *string
	nowPlayingMutex       sync.Mutex
	nowPlayingUpdateStop  chan struct{}
	nowPlayingCurrentItem *GuildQueueItem
	permFallbackSent      atomic.Bool // prevents per-song spam of the reinstall notice

	// Player-scoped context: cancelled by Reset() to stop all ad-hoc goroutines
	// (e.g. voice recovery retries) that don't have a dedicated stop channel.
	playerCtx    context.Context
	playerCancel context.CancelFunc

	// volumeMu serializes this player's volume updates (/volume and the cold-load
	// reload) and volumeRevision fences a late reload against newer commands.
	volumeMu       sync.Mutex
	volumeRevision uint64
}

// LockGuildVolume locks this player's volume update section and returns a release
// func plus the current revision. Call BumpVolumeRevision under the lock after a
// successful /volume so a late reload can detect it was superseded.
func (p *GuildPlayer) LockGuildVolume() (func(), uint64) {
	p.volumeMu.Lock()
	return p.volumeMu.Unlock, p.volumeRevision
}

// BumpVolumeRevision records a successful /volume; call while holding the lock.
func (p *GuildPlayer) BumpVolumeRevision() {
	p.volumeRevision++
}

type GuildQueueItemInteraction struct {
	UserID           string
	InteractionToken string
	AppID            string
}

type GuildQueueItem struct {
	streamResolveOnce sync.Once
	RecoveryOffset    time.Duration // preserved only on the interrupted item
	Video             youtube.VideoResponse
	Stream            *youtube.YoutubeStream
	streamReady       chan struct{} // closed by handleAdd when Stream is set; replaces the busy-poll
	LoadResult        *audio.LoadResult
	ProbedDuration    time.Duration
	AddedAt           time.Time
	Interaction       *GuildQueueItemInteraction
	LoadAttempts      int
	MaxAttempts       int
	Context           context.Context         // Sentry context for tracing
	Commentary        string                  // AI-generated commentary for this song
	IsRadioPick       bool                    // Whether this song was auto-queued by radio mode
	FallbackVideos    []youtube.VideoResponse // Alternate candidates to try if primary is age-restricted (search results only)
	DeezerMeta        *deezer.TrackMeta       // Deezer enrichment metadata (BPM, genre, album art, etc.)
}

type GuildQueue struct {
	Items         []*GuildQueueItem
	Listening     bool
	Mutex         sync.Mutex
	notifications chan QueueEvent
}

type Controller struct {
	// Guild players remain owned by the controller for its process lifetime;
	// there is currently no per-guild removal or shutdown path.
	sessions map[string]*GuildPlayer
	discord  *discordgo.Session
	spotify  *spotifyclient.Client
	db       *database.Database
	mu       sync.RWMutex // protects sessions map
}

func NewController(db *database.Database) (*Controller, error) {
	discord, err := discord.NewSession()
	if err != nil {
		log.Fatalf("Error creating Discord session: %v", err)
		return nil, err
	}

	if discord == nil {
		return nil, errors.New("failed to create discord session")
	}

	// Set Discord session in database for username lookups
	if db != nil {
		db.SetSession(discord)
	}

	if config.Config.Spotify.Enabled {
		err = spotify.NewSpotifyClient()
		if err != nil {
			log.Fatalf("Error creating Spotify client: %v", err)
			return nil, err
		}

		if spotify.Spotify == nil {
			return nil, errors.New("failed to create Spotify client")
		}
	}

	return &Controller{
		sessions: make(map[string]*GuildPlayer),
		discord:  discord,
		spotify:  spotify.Spotify,
		db:       db,
	}, nil
}

type ActiveSession struct {
	GuildID   string
	GuildName string
}

func (c *Controller) GetActiveSessions() []ActiveSession {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var sessions []ActiveSession
	for _, player := range c.sessions {
		player.VoiceChannelMutex.RLock()
		hasVC := player.VoiceConnection != nil
		player.VoiceChannelMutex.RUnlock()

		if hasVC {
			sessions = append(sessions, ActiveSession{
				GuildID:   player.GuildID,
				GuildName: player.getGuildName(),
			})
		}
	}
	return sessions
}

func (c *Controller) GetDB() *database.Database {
	return c.db
}

func (c *Controller) GetPlayer(guildID string) *GuildPlayer {
	// Fast path: read lock allows concurrent lookups without contention.
	c.mu.RLock()
	if existing, ok := c.sessions[guildID]; ok {
		c.mu.RUnlock()
		return existing
	}
	c.mu.RUnlock()

	// Slow path: need to create a new player. Upgrade to write lock and
	// double-check in case another goroutine created it between the two locks.
	c.mu.Lock()
	defer c.mu.Unlock()

	if existing, ok := c.sessions[guildID]; ok {
		return existing
	}

	player, err := audio.NewPlayer()

	if err != nil {
		log.Errorf("Error creating player: %s", err)
		sentry.CaptureException(err)
		return nil
	}

	if numericGuildID, parseErr := strconv.ParseUint(guildID, 10, 64); parseErr == nil {
		player.SetDiagnosticGuildID(numericGuildID)
	}

	playerCtx, playerCancel := context.WithCancel(context.Background())
	ps := newPlaybackState()
	player.SetTTSConsumer(ps)

	session := &GuildPlayer{
		// inject the global discord session to the player
		// todo: I think I could just make this a global variable
		Discord:       c.discord,
		DB:            c.db,
		GuildID:       guildID,
		playbackState: ps,
		Queue: &GuildQueue{
			notifications: make(chan QueueEvent, 100),
		},
		Loader:               audio.NewLoader(),
		Player:               player,
		LastActivityAt:       time.Now(),
		idleCheckStop:        make(chan struct{}),
		queueListenerStop:    make(chan struct{}),
		playbackListenerStop: make(chan struct{}),
		loadListenerStop:     make(chan struct{}),
		ttsWatcherStop:       make(chan struct{}),
		SongHistory:          NewSongHistory(20),
		playerCtx:            playerCtx,
		playerCancel:         playerCancel,
	}

	// Load announce settings from DB — default to enabled; only disable when explicitly stored as "false"
	if val, _ := c.db.GetGuildSetting(guildID, "announce_enabled"); val != "false" {
		session.SetAnnounceEnabled(true)
	}
	if val, _ := c.db.GetGuildSetting(guildID, "announce_voice"); val != "" {
		session.SetAnnounceVoice(val)
	} else {
		defaultVoice := "Aoede"
		if provider := tts.Get(); provider != nil {
			defaultVoice = provider.DefaultVoice()
		}
		session.SetAnnounceVoice(defaultVoice)
	}

	// Load the persisted per-guild volume (including zero). Absent or invalid
	// values leave the player's default.
	applyGuildVolume(session, c.db, guildID)

	session.listenForQueueEvents()
	session.listenForPlaybackEvents()
	session.listenForLoadEvents()
	session.startIdleChecker()
	session.startTTSWatcher()

	c.sessions[guildID] = session
	return session
}

// defaultGuildVolume is the volume a player starts at and the value a reload
// restores when the stored setting is confirmed missing or invalid.
const defaultGuildVolume = 100

// applyGuildVolumeValueFn publishes a decoded volume under the deadline; it is a
// seam so tests can force the initial publication-expiry path.
var applyGuildVolumeValueFn = applyGuildVolumeValueLocked

// applyGuildVolumeRetry runs the cold-load retry; it is a seam so tests can
// control the background goroutine deterministically.
var applyGuildVolumeRetry = retryApplyGuildVolume

// applyGuildVolume loads and applies a player's persisted volume (including 0).
// A read error mutes the player and starts an owned retry so a saved mute is not
// lost; an absent or invalid setting keeps the player's default.
func applyGuildVolume(player *GuildPlayer, db *database.Database, guildID string) {
	if player == nil || player.Player == nil || db == nil {
		return
	}

	// Capture the observed revision so the retry can detect a newer /volume.
	release, baseline := player.LockGuildVolume()
	release()

	// One shared budget covers the initial read and the whole retry.
	deadline := time.Now().Add(volumeReloadDeadline)

	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	val, err := db.GetGuildSettingContext(ctx, guildID, "volume")
	cancel()
	if err != nil {
		// Safe state: mute until the saved value can be read, then retry within the
		// budget. Do not silently cache the default, which could be louder than a
		// saved mute.
		player.Player.SetVolume(0)
		log.WithError(err).Warnf("applyGuildVolume: read failed for guild %s; muting until reload succeeds", guildID)
		go retryApplyGuildVolume(player, db, guildID, baseline, deadline)
		return
	}
	// Initial load: an absent/invalid setting keeps the player's current value
	// (its creation default), so restoreDefault is false. applyGuildVolumeValueFn
	// is a seam so tests can force the publication-expiry path.
	if !applyGuildVolumeValueFn(player, val, baseline, deadline, false) {
		// The read succeeded but publication missed the budget (e.g. lock
		// contention). Do not leave the creation default live, which could be
		// louder than a saved mute: mute, then start a FRESH retry window to
		// publish the saved value once the lock is free. This differs from a read
		// timeout, where the initial read and the retry share one budget; there is
		// no single total budget across both cases.
		player.Player.SetVolume(0)
		log.Warnf("applyGuildVolume: could not publish guild %s volume within the budget; muting and retrying", guildID)
		go applyGuildVolumeRetry(player, db, guildID, baseline, time.Now().Add(volumeReloadDeadline))
	}
}

// applyGuildVolumeValueLocked decodes a stored volume string and, if no /volume
// command superseded the reload (revision still equals baseline), publishes it
// under the player volume lock. The value is decoded BEFORE the final deadline
// check so a slow parse (e.g. a long leading-zero string) cannot slip past it,
// and the deadline is rechecked while holding the lock immediately before
// publishing (a linearization check, not an atomic wall-clock store). For an
// absent/invalid value, restoreDefault publishes the default (the retry, undoing
// the temporary safe mute); otherwise the player's current value is kept (the
// initial load). It returns false if the lock could not be acquired or the
// deadline had passed at the linearization point.
func applyGuildVolumeValueLocked(player *GuildPlayer, val string, baseline uint64, deadline time.Time, restoreDefault bool) bool {
	volume, valid := parseGuildVolume(val)

	for time.Now().Before(deadline) {
		if player.volumeMu.TryLock() {
			// Linearization check: recheck immediately before publishing.
			if !time.Now().Before(deadline) {
				player.volumeMu.Unlock()
				return false
			}
			if player.volumeRevision == baseline { // no /volume command superseded the reload
				switch {
				case valid:
					player.Player.SetVolume(volume)
				case restoreDefault:
					// Missing or invalid: restore the default rather than keeping
					// the temporary safe mute.
					player.Player.SetVolume(defaultGuildVolume)
				}
			}
			player.volumeMu.Unlock()
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// volumeReloadDeadline budgets the cold-load reload attempt: our loop, backoff
// and lock wait. It does not bound an in-progress driver wait (see the scope note
// on retryApplyGuildVolume). It is owned by the controller and independent of
// playback Reset. It is a var so tests can shorten it.
var volumeReloadDeadline = 5 * time.Second

// retryApplyGuildVolume retries a failed volume read within a single shared
// budget (deadline) that also covered the initial read. It has its own lifetime,
// independent of playback Reset (it never reads the player's playback context,
// which Reset replaces), so it neither races Reset nor leaves the player
// permanently muted while the database recovers. Backoff is clipped to the
// remaining budget and the value is applied under the player volume lock
// acquired with the same deadline, with the deadline rechecked while holding the
// lock immediately before publishing: that under-lock check is the decision
// point, not an atomic wall-clock store, so a slow /volume write cannot block the
// reload and a publish decision made after expiry does not happen. The value is
// applied only if no /volume command superseded the reload (revision still equals
// baseline); a confirmed missing/invalid setting restores the default.
//
// Scope: the modernc SQLite driver's internal wait is not cancelled by the
// context, and its exclusive WAL/shared-cache locking can wait beyond both the
// context deadline and the connection's busy_timeout, so a single in-progress
// read may overrun the budget. The budget bounds our loop, backoff and lock wait,
// and the final deadline is a linearization check under the volume lock
// immediately before publishing, not an atomic wall-clock store. If no read
// succeeds within the budget the player stays muted until an explicit /volume or
// a new player.
func retryApplyGuildVolume(player *GuildPlayer, db *database.Database, guildID string, baseline uint64, deadline time.Time) {
	for attempt := 0; time.Now().Before(deadline); attempt++ {
		backoff := time.Duration(attempt+1) * 50 * time.Millisecond
		if remaining := time.Until(deadline); backoff > remaining {
			backoff = remaining
		}
		if backoff > 0 {
			time.Sleep(backoff)
		}
		if !time.Now().Before(deadline) {
			break
		}

		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		val, err := db.GetGuildSettingContext(ctx, guildID, "volume")
		cancel()
		if err != nil {
			continue
		}
		if applyGuildVolumeValueLocked(player, val, baseline, deadline, true) {
			return
		}
	}
	log.Warnf("applyGuildVolume: giving up reading guild %s volume before the deadline; volume left muted until an explicit /volume or a new player", guildID)
}

// parseGuildVolume parses a stored volume string into a valid 0..150 value.
func parseGuildVolume(val string) (int, bool) {
	if val == "" {
		return 0, false
	}
	volume, err := strconv.Atoi(val)
	if err != nil || volume < 0 || volume > 150 {
		return 0, false
	}
	return volume, true
}

// WaitForStreamURL blocks until the stream URL is ready or a 30-second timeout
// elapses. Returns true if the stream is ready, false on timeout.
// handleAdd signals readiness by closing item.streamReady.
func (item *GuildQueueItem) WaitForStreamURL() bool {
	if item.streamReady == nil {
		// Fallback: item was created without a ready channel (shouldn't happen in
		// normal flow, but be defensive).
		return item.Stream != nil
	}
	select {
	case <-item.streamReady:
		return item.Stream != nil
	case <-time.After(30 * time.Second):
		return false
	}
}

func (p *GuildPlayer) Reset(ctx context.Context, interaction *GuildQueueItemInteraction) {
	resetOwner := p.beginResetLifecycle()
	defer p.endResetLifecycle(resetOwner)

	// Cancel the player-scoped context first. This unblocks any in-flight
	// goroutines (e.g. voice recovery retries sleeping on a timer) that
	// select on playerCtx.Done(). Replace with a fresh context immediately.
	p.playerCancel()
	p.playerCtx, p.playerCancel = context.WithCancel(context.Background())
	p.stopVoiceConnectionMonitor()

	p.radioStartMu.Lock()
	p.radioStartAnnouncement = nil
	p.radioStartGen++
	p.radioStartMu.Unlock()

	// Stop all event listener goroutines via their stop channels.
	p.stopIdleChecker()
	select {
	case p.queueListenerStop <- struct{}{}:
	default:
	}
	if p.ttsWatcherStop != nil {
		close(p.ttsWatcherStop)
		p.ttsWatcherStop = nil
	}

	// Flush audio and voice connection before touching queue state.
	if p.Player != nil {
		p.Player.Stop()
	}
	if p.playbackState != nil {
		p.playbackState.ClearNext()
	}
	// Disconnect from voice to ensure a clean rejoin on next play.
	// Without this, the voice connection can go stale after reset,
	// causing the next play command to hang.
	operation, acquired := p.acquireVoiceOperation(context.Background(), true)
	if acquired {
		func() {
			defer p.releaseVoiceOperation(operation)
			p.disconnectVoiceConnection(true)
		}()
	}

	// Reset queue and song state under their respective locks.
	// Keep the Queue.Mutex scope tight — only cover the state mutation.
	p.Queue.Mutex.Lock()
	p.Queue.Listening = false
	p.Queue.Items = nil
	p.Queue.Mutex.Unlock()

	if p.playbackState != nil {
		p.playbackState.ClearCurrent()
		p.syncNextFromQueue()
	}

	p.currentItemMutex.Lock()
	p.CurrentItem = nil
	p.currentItemMutex.Unlock()

	p.MarkActivity()

	// Restart reset-scoped workers. The playback and load notification listeners
	// are process-lifetime for this GuildPlayer; each remains the sole consumer
	// of its notification channel across reset epochs.
	p.voiceLifecycleMu.Lock()
	p.idleCheckStop = make(chan struct{})
	p.voiceLifecycleMu.Unlock()
	p.queueListenerStop = make(chan struct{})
	p.startIdleChecker()
	p.listenForQueueEvents()
	p.startTTSWatcher()
	p.endResetLifecycle(resetOwner)

	// Fire the user-facing Discord followup outside any lock.
	if p.resetFollowup != nil {
		p.resetFollowup(interaction, "the player has been reset")
	} else {
		go discord.SendFollowup(&discord.FollowUpRequest{
			Token:   interaction.InteractionToken,
			AppID:   interaction.AppID,
			UserID:  interaction.UserID,
			Content: "the player has been reset",
		})
	}
}

func (p *GuildPlayer) GetNext() *GuildQueueItem {
	p.Queue.Mutex.Lock()
	defer p.Queue.Mutex.Unlock()
	if len(p.Queue.Items) > 0 {
		log.Tracef("returning next song in queue: %s", p.Queue.Items[0].Video.Title)
		return p.Queue.Items[0]
	}
	return nil
}

func (p *GuildPlayer) popQueue() {
	logger := log.WithFields(log.Fields{
		"module":  "controller",
		"method":  "popQueue",
		"guildID": p.GuildID,
	})

	p.Queue.Mutex.Lock()
	defer p.Queue.Mutex.Unlock()
	if len(p.Queue.Items) > 0 {
		// Clear LoadResult reference to allow GC to reclaim ~55MB audio buffer
		if p.Queue.Items[0].LoadResult != nil {
			p.Queue.Items[0].LoadResult = nil
		}
		p.Queue.Items[0] = nil // Clear pointer to allow GC

		if len(p.Queue.Items) > 1 {
			p.Queue.Items = p.Queue.Items[1:]
			logger.Tracef("popped queue, next up: %s", p.Queue.Items[0].Video.Title)
		} else {
			logger.Tracef("no more songs in queue, resetting to empty")
			p.Queue.Items = []*GuildQueueItem{}
		}
	}
}

func (p *GuildPlayer) loadNext() {
	if p.playbackRecovering.Load() {
		return
	}
	next := p.GetNext()
	if next != nil {
		p.ensureStreamResolution(next)
		log.Tracef("loading next song: %s", next.Video.Title)

		if !next.WaitForStreamURL() {
			select {
			case <-next.streamReady:
				// handleAdd explicitly closed streamReady (already returned) — safe to remove
				log.Warnf("stream URL not available for %s, removing from queue", next.Video.Title)
				p.removeItemByVideoID(next.Video.VideoID)
			default:
				// True 30s timeout — handleAdd still running, leave item in place
				log.Warnf("stream URL timed out for %s, skipping preload", next.Video.Title)
			}
			return
		}

		ctx := next.Context
		if ctx == nil {
			ctx = context.Background()
		}
		p.startTaggedLoad(ctx, next)
	}
}

func (p *GuildPlayer) playNext() {
	if p.playbackRecovering.Load() {
		return
	}
	next := p.GetNext()
	if next != nil {
		p.ensureStreamResolution(next)
		log.Tracef("next up: %s", next.Video.Title)

		// Get context from queue item
		ctx := next.Context
		if ctx == nil {
			ctx = context.Background()
		}

		// Wait up to 30 seconds for the stream URL to be ready (set by handleAdd).
		if next.Stream == nil {
			log.Debugf("waiting for stream to be ready for %s", next.Video.Title)

			if next.Interaction != nil {
				go discord.UpdateMessage(&discord.FollowUpRequest{
					Token:           next.Interaction.InteractionToken,
					AppID:           next.Interaction.AppID,
					UserID:          next.Interaction.UserID,
					Content:         "loading " + next.Video.Title + "...",
					GenerateContent: false,
				})
			}

			if !next.WaitForStreamURL() {
				select {
				case <-next.streamReady:
					// handleAdd explicitly closed streamReady (already returned) — safe to remove and advance
					log.Warnf("stream URL not available for %s, skipping", next.Video.Title)
					p.removeItemByVideoID(next.Video.VideoID)
					p.playNext()
				default:
					// True 30s timeout — handleAdd still running, leave item in place
					log.Warnf("stream URL timed out for %s", next.Video.Title)
				}
				return
			}
		}

		if next.LoadResult == nil {
			// load the stream
			// playback will start when the loader has finished
			p.startTaggedLoad(ctx, next)
		} else {
			// if song has already been loaded, play it
			log.Tracef("next song is already loaded, playing")
			go p.play(ctx, next.LoadResult)
		}
	} else {
		log.Tracef("no more songs in queue, stopping player")
		if p.playbackState != nil {
			p.playbackState.ClearCurrent()
		}
	}
}

func (p *GuildPlayer) play(ctx context.Context, data *audio.LoadResult) {
	p.playWithIdleGuard(ctx, data, nil)
}

func (p *GuildPlayer) playWithIdleGuard(ctx context.Context, data *audio.LoadResult, item *GuildQueueItem) {
	p.playbackEventsMu.Lock()
	if data == nil || p.playbackRecovering.Load() || data.PlaybackEpoch != p.playbackEpoch.Load() || p.activePlaybackData == data {
		p.playbackEventsMu.Unlock()
		return
	}
	p.VoiceChannelMutex.RLock()
	vc := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if vc == nil {
		p.playbackEventsMu.Unlock()
		return
	}
	if item != nil {
		p.Queue.Mutex.Lock()
		stillHead := len(p.Queue.Items) > 0 && p.Queue.Items[0] == item
		valid := stillHead && item.LoadResult == data && data.LoadRequestID != 0 && p.idleAdvanceItem == item && p.idleAdvanceEpoch == data.PlaybackEpoch
		if !valid || p.playbackState == nil || p.Player == nil || p.playbackState.Current() != nil || p.Player.IsPlaying() || p.activePlaybackData != nil {
			// A stale result for the same item must not erase a newer load's intent.
			if !stillHead && p.idleAdvanceItem == item {
				p.idleAdvanceItem = nil
			}
			p.Queue.Mutex.Unlock()
			p.playbackEventsMu.Unlock()
			return
		}
		// Reserve under the same queue lock as the head/result identity check.
		p.activePlaybackData = data
		p.idleAdvanceItem = nil
		p.Queue.Mutex.Unlock()
	}
	p.activePlaybackData = data
	ctx, cancel := p.contextForPlaybackEpoch(ctx)
	epoch := data.PlaybackEpoch
	p.playbackEventsMu.Unlock()
	defer cancel()
	defer func() {
		p.playbackEventsMu.Lock()
		if p.activePlaybackData == data {
			p.activePlaybackData = nil
			if p.idleAdvanceItem != nil && p.idleAdvanceEpoch == p.playbackEpoch.Load() && !p.playbackRecovering.Load() {
				p.Queue.Mutex.Lock()
				stillHead := len(p.Queue.Items) > 0 && p.Queue.Items[0] == p.idleAdvanceItem
				p.Queue.Mutex.Unlock()
				if stillHead {
					go p.prepareNextForEpochInternal(p.idleAdvanceEpoch, true, true)
				} else {
					p.idleAdvanceItem = nil
				}
			}
		}
		p.playbackEventsMu.Unlock()
	}()
	p.MarkActivity()

	// Play radio-start announcement if one was pre-generated by startRadioMode.
	p.radioStartMu.Lock()
	radioAnn := p.radioStartAnnouncement
	p.radioStartAnnouncement = nil
	p.radioStartMu.Unlock()
	if radioAnn != nil {
		p.Player.PlayAnnouncementWithEpoch(ctx, radioAnn, vc, epoch)
	}

	if err := p.Player.PlayWithEpoch(ctx, data, vc, epoch); err != nil {
		sentryhelper.CaptureException(ctx, err)
		log.Errorf("Error starting stream: %v", err)
	}
}

func (p *GuildPlayer) ensureStreamResolution(item *GuildQueueItem) {
	if item == nil || item.streamReady == nil {
		return
	}
	select {
	case <-item.streamReady:
		return
	default:
	}
	item.streamResolveOnce.Do(func() { go p.resolveStream(item) })
}

func (p *GuildPlayer) getVideoStream(ctx context.Context, video youtube.VideoResponse) (*youtube.YoutubeStream, error) {
	if p.streamResolver != nil {
		return p.streamResolver(ctx, video)
	}
	return youtube.GetVideoStream(ctx, video)
}

func (p *GuildPlayer) handleAdd(event QueueEvent) {
	// Resolve the head and one successor eagerly; later items are started when
	// they become the head, so bulk playlists cannot monopolize extractors.
	if index := p.getIndexForItem(event.Item); index >= 0 && index <= 1 {
		p.ensureStreamResolution(event.Item)
	}
}

// A failed idle head needs the normal next-item path to remove it and advance.
// Playback admission remains fenced by the current epoch and exact queue head.
func (p *GuildPlayer) advanceFailedIdleHead(item *GuildQueueItem) {
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	if p.playbackRecovering.Load() || p.playbackState == nil || p.Player == nil || p.GetNext() != item || p.playbackState.Current() != nil || p.Player.IsPlaying() {
		return
	}
	p.VoiceChannelMutex.RLock()
	connected := p.VoiceConnection != nil && p.VoiceChannelID != nil
	p.VoiceChannelMutex.RUnlock()
	if connected {
		p.idleAdvanceItem, p.idleAdvanceEpoch = item, p.playbackEpoch.Load()
		go p.prepareNextForEpochInternal(p.playbackEpoch.Load(), true, true)
	}
}

func (p *GuildPlayer) resolveStream(item *GuildQueueItem) {
	event := QueueEvent{Type: EventAdd, Item: item}
	log.Tracef("resolving stream for: %s", event.Item.Video.Title)

	// Get context from queue item (isolated per-command)
	ctx := event.Item.Context
	if ctx == nil {
		ctx = context.Background()
	}

	// Add breadcrumb for queue add
	sentryhelper.AddBreadcrumb(ctx, &sentry.Breadcrumb{
		Category: "queue",
		Message:  "Song added to queue: " + event.Item.Video.Title,
		Level:    sentry.LevelInfo,
		Data: map[string]interface{}{
			"video_id":   event.Item.Video.VideoID,
			"title":      event.Item.Video.Title,
			"guild_id":   p.GuildID,
			"guild_name": p.getGuildName(),
		},
	})

	resolve := func(video youtube.VideoResponse) (*youtube.YoutubeStream, error) {
		return resolveStreamWhileQueued(ctx, func() bool {
			return p.getIndexForItem(event.Item) >= 0
		}, func(ctx context.Context) (*youtube.YoutubeStream, error) {
			return p.getVideoStream(ctx, video)
		})
	}
	stream, err := resolve(event.Item.Video)
	if errors.Is(err, context.Canceled) {
		if event.Item.streamReady != nil {
			close(event.Item.streamReady)
		}
		return
	}
	if err != nil {
		if errors.Is(err, youtube.ErrAgeRestricted) {
			// Try fallback search results before giving up (search-result path only;
			// direct URL requests have no fallbacks so FallbackVideos will be nil).
			for i, fallback := range event.Item.FallbackVideos {
				log.Infof("Primary video age-restricted, trying fallback %d/%d: %s (%s)",
					i+1, len(event.Item.FallbackVideos), fallback.Title, fallback.VideoID)
				fallbackStream, fallbackErr := resolve(fallback)
				if errors.Is(fallbackErr, context.Canceled) {
					if event.Item.streamReady != nil {
						close(event.Item.streamReady)
					}
					return
				}
				if fallbackErr == nil {
					// Fallback worked — swap in the new video silently and continue
					log.Infof("Fallback succeeded: %s (%s)", fallback.Title, fallback.VideoID)
					event.Item.Video = fallback
					stream = fallbackStream
					goto streamReady
				}
				if !errors.Is(fallbackErr, youtube.ErrAgeRestricted) {
					// Non-age-gate failure on a fallback — stop trying, fall through to error message
					log.Warnf("Fallback %d failed with non-age-gate error: %s", i+1, fallbackErr)
					break
				}
				log.Warnf("Fallback %d also age-restricted: %s", i+1, fallback.Title)
			}

			// Radio/loop/recovery items may have no interaction to update.
			if event.Item.Interaction != nil {
				// All options exhausted — send a user-friendly Gemini message
				directRequest := len(event.Item.FallbackVideos) == 0
				msg := gemini.GenerateAgeRestrictedResponse(ctx, directRequest)
				go discord.UpdateMessage(&discord.FollowUpRequest{
					Token:   event.Item.Interaction.InteractionToken,
					AppID:   event.Item.Interaction.AppID,
					UserID:  event.Item.Interaction.UserID,
					Content: msg,
					Flags:   64,
				})
			}
			if event.Item.streamReady != nil {
				close(event.Item.streamReady)
			}
			p.advanceFailedIdleHead(event.Item)
			return
		}

		log.Errorf("Error getting video stream: %s", err)
		sentryhelper.CaptureException(ctx, err)
		if event.Item.Interaction != nil {
			request := &discord.FollowUpRequest{
				Token:   event.Item.Interaction.InteractionToken,
				AppID:   event.Item.Interaction.AppID,
				UserID:  event.Item.Interaction.UserID,
				Content: fmt.Sprintf("❌ Can't play **%s** right now. Please try again later.", event.Item.Video.Title),
				Flags:   64,
			}
			update := p.updateMessage
			if update == nil {
				update = discord.UpdateMessage
			}
			go update(request)
		}
		if event.Item.streamReady != nil {
			close(event.Item.streamReady)
		}
		p.advanceFailedIdleHead(event.Item)
		return
	}
streamReady:
	log.Tracef("got stream for %s", event.Item.Video.Title)
	event.Item.Stream = stream
	// Signal any goroutine waiting in WaitForStreamURL.
	if event.Item.streamReady != nil {
		close(event.Item.streamReady)
	}

	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	if p.playbackRecovering.Load() || p.getIndexForItem(event.Item) < 0 {
		return
	}
	epoch := p.playbackEpoch.Load()

	p.VoiceChannelMutex.RLock()
	vc := p.VoiceConnection
	vcid := p.VoiceChannelID
	p.VoiceChannelMutex.RUnlock()

	shouldPlay := vc != nil &&
		vcid != nil &&
		p.playbackState.Current() == nil &&
		!p.Player.IsPlaying()

	// if the player is stopped, or not loading anything, play the next song in the queue
	if shouldPlay {
		next := p.GetNext()
		if next == nil {
			return
		}
		log.Tracef("no song playing, starting load job for: %s", next.Video.Title)
		nextCtx := next.Context
		if nextCtx == nil {
			nextCtx = context.Background()
		}
		p.startTaggedLoad(nextCtx, next)
		return
	}

	// Refresh transition TTS when a song is queued while playback is active.
	// The TTS watcher goroutine will read the updated next state and regenerate.
	// syncNextFromQueue calls SetNext which triggers SignalRegen automatically.
	if !shouldPlay {
		go p.syncNextFromQueueForEpoch(epoch)
	}

	index := p.getIndexForItem(event.Item)
	log.Tracef("song is %d in the queue", index)
	if index == 0 {
		log.Tracef("song is next up, loading from stream url")
		go p.loadNextForEpoch(epoch)
		return
	}
}

func (p *GuildPlayer) JoinVoiceChannel(userID string) error {
	p.voiceLifecycleMu.Lock()
	baseline := p.voiceLifecycleGeneration
	blocked := p.resetInProgress
	p.voiceLifecycleMu.Unlock()
	if blocked {
		return ErrVoiceResetInProgress
	}
	voiceState, err := p.getUserVoiceState(userID)
	if err != nil {
		sentry.CaptureException(err)
		log.Errorf("Error getting voice state: %s", err)
		return err
	}

	if voiceState == nil {
		return errors.New("voice state not found")
	}
	_, err = p.joinVoiceChannelForLifecycleFromBaseline(userID, voiceState.ChannelID, baseline)
	return err
}

// PrepareQueueAdmission preserves the existing requester-channel lookup and
// join-or-stay policy, then returns an app-owned token for queue insertion.
// The token is based on the controller's recorded channel and lifecycle; it
// does not prove that the underlying Discord transport is attached or ready.
// The caller should use it for every enqueue in this request. Reading the
// invoking user's channel here prevents a stale handler precheck from
// selecting a channel the user had already left before this lookup. It is a
// point-in-time snapshot; later requester movement is not monitored.
func (p *GuildPlayer) PrepareQueueAdmission(userID string) (QueueAdmissionToken, error) {
	if userID == "" {
		return QueueAdmissionToken{}, errors.New("user is required")
	}
	p.voiceLifecycleMu.Lock()
	baseline := p.voiceLifecycleGeneration
	blocked := p.resetInProgress || p.voiceRecoveryActive || p.voiceOperation != nil
	resetting := p.resetInProgress
	p.voiceLifecycleMu.Unlock()
	if blocked {
		if resetting {
			return QueueAdmissionToken{}, ErrVoiceResetInProgress
		}
		return QueueAdmissionToken{}, ErrVoiceTransitionInProgress
	}
	voiceState, err := p.getUserVoiceState(userID)
	if err != nil {
		return QueueAdmissionToken{}, err
	}
	if voiceState == nil || voiceState.ChannelID == "" {
		return QueueAdmissionToken{}, ErrUserNotInVoiceChannel
	}
	requesterChannelID := voiceState.ChannelID
	p.VoiceChannelMutex.RLock()
	vc := p.VoiceConnection
	storedChannel := p.VoiceChannelID
	p.VoiceChannelMutex.RUnlock()
	p.playbackEventsMu.Lock()
	p.voiceLifecycleMu.Lock()
	if p.resetInProgress || p.voiceRecoveryActive || p.voiceOperation != nil || p.voiceLifecycleGeneration != baseline {
		resetting := p.resetInProgress
		p.voiceLifecycleMu.Unlock()
		p.playbackEventsMu.Unlock()
		if resetting {
			return QueueAdmissionToken{}, ErrVoiceResetInProgress
		}
		return QueueAdmissionToken{}, ErrVoiceTransitionInProgress
	}
	if token, current := p.queueAdmissionTokenLocked(userID, requesterChannelID, vc, storedChannel); current {
		p.voiceLifecycleMu.Unlock()
		p.playbackEventsMu.Unlock()
		return token, nil
	}
	p.voiceLifecycleMu.Unlock()
	p.playbackEventsMu.Unlock()
	return p.joinVoiceChannelForLifecycleFromBaseline(userID, requesterChannelID, baseline)
}

func (p *GuildPlayer) getUserVoiceState(userID string) (*discord.VoiceState, error) {
	if p.userVoiceState != nil {
		return p.userVoiceState(userID, p.GuildID)
	}
	return discord.GetMemberVoiceState(&userID, &p.GuildID)
}

// MarkActivity records user or playback activity for the idle disconnect
// worker. Callers should use this instead of writing LastActivityAt directly.
func (p *GuildPlayer) MarkActivity() {
	p.activityMu.Lock()
	p.LastActivityAt = time.Now()
	p.activityMu.Unlock()
}

func (p *GuildPlayer) lastActivityAt() time.Time {
	p.activityMu.RLock()
	defer p.activityMu.RUnlock()
	return p.LastActivityAt
}

// queueAdmissionTokenLocked requires playbackEventsMu and voiceLifecycleMu.
// It validates only controller-owned state and deliberately does not read the
// SDK's mutable Ready or ChannelID fields.
func (p *GuildPlayer) queueAdmissionTokenLocked(userID, channelID string, vc *discordgo.VoiceConnection, storedChannel *string) (QueueAdmissionToken, bool) {
	if p.resetInProgress || p.voiceRecoveryActive || p.voiceOperation != nil || p.playbackRecovering.Load() {
		return QueueAdmissionToken{}, false
	}
	p.VoiceChannelMutex.RLock()
	currentVC := p.VoiceConnection
	currentChannel := p.VoiceChannelID
	p.VoiceChannelMutex.RUnlock()
	if vc == nil || currentVC != vc || storedChannel == nil || currentChannel == nil || *storedChannel != *currentChannel {
		return QueueAdmissionToken{}, false
	}
	actualChannelID := *currentChannel
	if actualChannelID != channelID {
		busy := p.Player != nil && p.Player.IsPlaying()
		if p.Queue != nil {
			p.Queue.Mutex.Lock()
			busy = busy || len(p.Queue.Items) > 0
			p.Queue.Mutex.Unlock()
		}
		if !busy {
			return QueueAdmissionToken{}, false
		}
	}
	return QueueAdmissionToken{owner: p, guildID: p.GuildID, userID: userID, channelID: actualChannelID, requestedChannelID: channelID, generation: p.voiceLifecycleGeneration, playbackEpoch: p.playbackEpoch.Load(), connection: vc}, true
}

// joinVoiceChannelForLifecycleFromBaseline serializes the Discord join/leave
// operation without holding controller locks over I/O. The baseline was
// captured before the caller's voice-state REST lookup, so stale requests can
// never claim a new generation after Reset or a newer join.
func (p *GuildPlayer) joinVoiceChannelForLifecycleFromBaseline(userID, channelID string, baseline uint64) (QueueAdmissionToken, error) {
	operation, acquired := p.acquireVoiceOperation(context.Background(), false)
	if !acquired {
		return QueueAdmissionToken{}, ErrVoiceTransitionInProgress
	}
	operationReleased := false
	defer func() {
		if !operationReleased {
			p.releaseVoiceOperation(operation)
		}
	}()
	generation, admitted, busyInOtherChannel := p.claimUserVoiceJoin(baseline, operation, channelID)
	if !admitted {
		if busyInOtherChannel {
			return QueueAdmissionToken{}, ErrVoiceBusyInOtherChannel
		}
		return QueueAdmissionToken{}, ErrVoiceLifecycleChanged
	}
	defer p.finishFailedUserVoiceJoin(generation)
	p.stopVoiceConnectionMonitor()

	vc, err := p.joinUserVoiceChannel(channelID)
	if err != nil {
		sentry.CaptureException(err)
		log.Errorf("Error joining voice channel: %s", err)
		return QueueAdmissionToken{}, err
	}
	if vc == nil {
		return QueueAdmissionToken{}, errors.New("voice join returned no connection")
	}
	now := time.Now()
	token, published := p.publishUserVoiceJoinWithAdmission(generation, vc, channelID, now, userID)
	if !published {
		// Reset, idle cleanup, or a newer user join superseded this network
		// operation. It must not publish over the newer lifecycle.
		p.disconnectVoice(vc)
		return QueueAdmissionToken{}, errors.New("voice join superseded by newer lifecycle change")
	}

	// Start monitoring voice connection health
	p.startVoiceConnectionMonitorForGeneration(generation)
	// Release serialization before breadcrumb enrichment performs Discord REST
	// lookups for channel and guild names.
	p.releaseVoiceOperation(operation)
	operationReleased = true

	// Add breadcrumb for voice channel join (uses global scope since this is a guild-level operation)
	sentry.AddBreadcrumb(&sentry.Breadcrumb{
		Category: "voice",
		Message:  "Joined voice channel: " + p.getChannelName(channelID),
		Level:    sentry.LevelInfo,
		Data: map[string]interface{}{
			"channel_id":   channelID,
			"channel_name": p.getChannelName(channelID),
			"guild_id":     p.GuildID,
			"guild_name":   p.getGuildName(),
		},
	})

	log.Tracef("joined voice channel: %s", channelID)

	return token, nil
}

func (p *GuildPlayer) claimUserVoiceJoin(baseline uint64, operation *voiceOperation, requestedChannelID string) (uint64, bool, bool) {
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	if p.resetInProgress || p.voiceOperation != operation || p.voiceLifecycleGeneration != baseline {
		return p.voiceLifecycleGeneration, false, false
	}
	p.VoiceChannelMutex.RLock()
	currentVoiceConnection := p.VoiceConnection
	currentChannelID := p.VoiceChannelID
	p.VoiceChannelMutex.RUnlock()
	if currentVoiceConnection != nil && currentChannelID != nil && *currentChannelID != requestedChannelID {
		busy := p.Player != nil && p.Player.IsPlaying()
		if p.Queue != nil {
			p.Queue.Mutex.Lock()
			busy = busy || len(p.Queue.Items) > 0
			p.Queue.Mutex.Unlock()
		}
		if busy {
			return p.voiceLifecycleGeneration, false, true
		}
	}
	p.invalidatePlaybackEpochLocked()
	p.invalidateVoiceRecoveryLocked()
	p.voiceLifecycleGeneration++
	return p.voiceLifecycleGeneration, true, false
}

func (p *GuildPlayer) acquireVoiceOperation(ctx context.Context, allowDuringReset bool) (*voiceOperation, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		p.voiceLifecycleMu.Lock()
		if p.resetInProgress && !allowDuringReset {
			p.voiceLifecycleMu.Unlock()
			return nil, false
		}
		if p.voiceOperation == nil {
			operation := &voiceOperation{done: make(chan struct{})}
			p.voiceOperation = operation
			p.voiceLifecycleMu.Unlock()
			return operation, true
		}
		done := p.voiceOperation.done
		p.voiceLifecycleMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, false
		case <-done:
		}
	}
}

func (p *GuildPlayer) releaseVoiceOperation(operation *voiceOperation) {
	p.voiceLifecycleMu.Lock()
	if p.voiceOperation == operation {
		p.voiceOperation = nil
		close(operation.done)
	}
	p.voiceLifecycleMu.Unlock()
}

func (p *GuildPlayer) joinUserVoiceChannel(channelID string) (*discordgo.VoiceConnection, error) {
	if p.userVoiceJoin != nil {
		return p.userVoiceJoin(channelID)
	}
	p.prepareVoiceConnectionForJoin()
	return discord.JoinVoiceChannel(p.Discord, p.GuildID, channelID)
}

// prepareVoiceConnectionForJoin clears discordgo's prior Ready bit before it
// reuses the guild's connection object. ChannelVoiceJoin updates ChannelID
// optimistically before Discord confirms the move; without this reset,
// waitUntilConnected can immediately succeed on the previous channel's Ready.
func (p *GuildPlayer) prepareVoiceConnectionForJoin() {
	if p.Discord == nil {
		return
	}
	p.Discord.RLock()
	vc := p.Discord.VoiceConnections[p.GuildID]
	p.Discord.RUnlock()
	if vc == nil {
		return
	}
	vc.Lock()
	vc.Ready = false
	vc.Unlock()
}

// speakOnVC safely calls Speaking() on the current voice connection under RLock.
// Safe to call from any goroutine; no-ops if the connection is nil.
func (p *GuildPlayer) speakOnVC(speaking bool) {
	p.VoiceChannelMutex.RLock()
	vc := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if vc != nil {
		vc.Speaking(speaking)
	}
}

// getGuildName looks up the guild name from Discord, falling back to ID if unavailable
func (p *GuildPlayer) getGuildName() string {
	if p.Discord == nil {
		return p.GuildID
	}
	guild, err := p.Discord.State.Guild(p.GuildID)
	if err != nil {
		// Try API call if not in cache
		guild, err = p.Discord.Guild(p.GuildID)
		if err != nil {
			return p.GuildID
		}
	}
	return guild.Name
}

// getChannelName looks up a channel name from Discord, falling back to ID if unavailable
func (p *GuildPlayer) getChannelName(channelID string) string {
	if p.Discord == nil || channelID == "" {
		return channelID
	}
	channel, err := p.Discord.State.Channel(channelID)
	if err != nil {
		// Try API call if not in cache
		channel, err = p.Discord.Channel(channelID)
		if err != nil {
			return channelID
		}
	}
	return channel.Name
}

// getVoiceChannelMemberNames returns display names of humans in the bot's voice channel.
func (p *GuildPlayer) getVoiceChannelMemberNames() []string {
	p.VoiceChannelMutex.RLock()
	vcID := p.VoiceChannelID
	p.VoiceChannelMutex.RUnlock()
	if vcID == nil || p.Discord == nil {
		return nil
	}

	guild, err := p.Discord.State.Guild(p.GuildID)
	if err != nil {
		return nil
	}

	botID := ""
	if p.Discord.State.User != nil {
		botID = p.Discord.State.User.ID
	}

	var names []string
	for _, vs := range guild.VoiceStates {
		if vs.ChannelID != *vcID || vs.UserID == botID {
			continue
		}
		name := ""
		if vs.Member != nil {
			name = vs.Member.DisplayName()
		}
		if name == "" && p.DB != nil {
			name = p.DB.GetOrFetchUsername(p.GuildID, vs.UserID)
		}
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

func (p *GuildPlayer) findQueueItemByVideoID(videoID string) (*GuildQueueItem, int) {
	p.Queue.Mutex.Lock()
	defer p.Queue.Mutex.Unlock()
	for i, item := range p.Queue.Items {
		if item.Video.VideoID == videoID {
			return item, i
		}
	}
	return nil, -1
}

func (p *GuildPlayer) removeItemByVideoID(videoID string) int {
	p.Queue.Mutex.Lock()
	defer p.Queue.Mutex.Unlock()
	for i, item := range p.Queue.Items {
		if item.Video.VideoID == videoID {
			// Clear references before removing to allow GC to reclaim memory
			if p.Queue.Items[i].LoadResult != nil {
				p.Queue.Items[i].LoadResult = nil
			}
			copy(p.Queue.Items[i:], p.Queue.Items[i+1:])
			p.Queue.Items[len(p.Queue.Items)-1] = nil // Clear trailing reference
			p.Queue.Items = p.Queue.Items[:len(p.Queue.Items)-1]
			log.Tracef("removed item by videoID: %s", videoID)
			return i
		}
	}
	log.Tracef("no item found by videoID: %s", videoID)
	return -1
}

// removeHeadIfSame makes the identity check and removal one queue operation.
func (p *GuildPlayer) removeHeadIfSame(item *GuildQueueItem) bool {
	p.Queue.Mutex.Lock()
	defer p.Queue.Mutex.Unlock()
	if len(p.Queue.Items) == 0 || p.Queue.Items[0] != item {
		return false
	}
	item.LoadResult = nil
	p.Queue.Items[0] = nil
	p.Queue.Items = p.Queue.Items[1:]
	return true
}

func (p *GuildPlayer) getIndexForItem(queueItem *GuildQueueItem) int {
	p.Queue.Mutex.Lock()
	defer p.Queue.Mutex.Unlock()
	for i, item := range p.Queue.Items {
		if item == queueItem {
			return i
		}
	}
	return -1
}

func (p *GuildPlayer) listenForQueueEvents() {
	stop := p.queueListenerStop
	p.Queue.Mutex.Lock()
	p.Queue.Listening = true
	p.Queue.Mutex.Unlock()
	go func() {
		for {
			select {
			case event, ok := <-p.Queue.notifications:
				if !ok {
					return
				}
				log.Tracef("Queue event: %s", event.Type)
				switch event.Type {
				case EventAdd:
					// Dispatch to a worker goroutine so yt-dlp (~1-2s) doesn't block
					// the queue listener from processing Skip/Clear events during
					// playlist loading. Each handleAdd call is independent — it
					// operates on its own event.Item and closes item.streamReady when done.
					go p.handleAdd(event)
				case EventSkip:
					log.Printf("Skipping to next song in queue")
					sentry.AddBreadcrumb(&sentry.Breadcrumb{
						Category: "queue",
						Message:  "Skip requested",
						Level:    sentry.LevelInfo,
						Data: map[string]interface{}{
							"guild_id":   p.GuildID,
							"guild_name": p.getGuildName(),
						},
					})
					p.Player.Stop()
					p.playNext()
					// If radio is on and the skip drained the queue, auto-fill like a natural song end would
					if p.IsRadioEnabled() && p.IsEmpty() && p.SongHistory.Len() > 0 {
						go p.tryQueueRadioSong()
					}
				case EventClear:
					log.Debug("queue has been cleared")
					// we don't stop playback here, we just dump the rest of the queue
				}
			case <-stop:
				return
			}
		}
	}()
}

// launchLoadRetryTask dispatches a load-retry follow-up task. The nil default is
// exactly `go fn()`; tests set loadRetryDispatch to register and join the work.
// Callers must invoke it outside playbackEventsMu so a hook never runs under a
// lock.
func (p *GuildPlayer) launchLoadRetryTask(fn func()) {
	if p.loadRetryDispatch != nil {
		p.loadRetryDispatch(fn)
		return
	}
	go fn()
}

// sendLoadFollowup delivers a load-listener followup. The nil default is exactly
// `go discord.SendFollowup(req)`; tests set loadFollowupDispatch to capture
// requests. Callers must invoke it outside playbackEventsMu so a hook never runs
// under a lock.
func (p *GuildPlayer) sendLoadFollowup(req *discord.FollowUpRequest) {
	if p.loadFollowupDispatch != nil {
		p.loadFollowupDispatch(req)
		return
	}
	go discord.SendFollowup(req)
}

func (p *GuildPlayer) listenForLoadEvents() {
	p.loadListenerOnce.Do(p.startLoadEventListener)
}

func (p *GuildPlayer) startLoadEventListener() {
	log.Tracef("listening for load events")
	stop := p.loadListenerStop
	done := p.loadListenerDone
	go func() {
		if done != nil {
			defer close(done)
		}
		for {
			select {
			case event, ok := <-p.Loader.Notifications:
				if !ok {
					return
				}
				if p.loadEventReceived != nil {
					p.loadEventReceived(event)
				}
				var retryTask func()
				var followupReq *discord.FollowUpRequest
				func() {
					p.playbackEventsMu.Lock()
					defer p.playbackEventsMu.Unlock()
					if p.playbackRecovering.Load() || event.PlaybackEpoch != p.playbackEpoch.Load() {
						return
					}
					log.Tracef("Load event: %s", event.Event)
					var queueItem *GuildQueueItem
					var queueIndex int
					queueItem, queueIndex = p.acceptTaggedLoad(event)
					if queueItem == nil {
						return
					}

					switch event.Event {
					case audio.PlaybackLoaded:
						if queueItem != nil && event.LoadResult != nil {
							queueItem.LoadResult = event.LoadResult
							queueItem.ProbedDuration = event.LoadResult.Duration
							currentSongNil := p.playbackState.Current() == nil
							if queueIndex == 0 && currentSongNil {
								log.Tracef("loaded song is next up, playing")
								ctx := queueItem.Context
								if ctx == nil {
									ctx = context.Background()
								}
								if p.idleAdvanceItem == queueItem && p.idleAdvanceEpoch == event.PlaybackEpoch {
									go p.playWithIdleGuard(ctx, event.LoadResult, queueItem)
								} else {
									go p.play(ctx, event.LoadResult)
								}
							} else {
								log.Tracef("loaded song ready for index %d, setting load result", queueIndex)
								queueItem.LoadResult = event.LoadResult
								queueItem.ProbedDuration = event.LoadResult.Duration
							}
						}
					case audio.PlaybackLoadCanceled:
						log.Tracef("load for %s canceled", *event.VideoID)
					case audio.PlaybackLoadError:
						err := event.Error
						var errStr string
						if err != nil {
							errStr = (*err).Error()
						}

						log.Tracef("[loaderror] queue item present: %t", queueItem != nil)

						if queueItem != nil {
							if queueItem.RecoveryOffset > 0 && !strings.Contains(errStr, "403 Forbidden") {
								queueItem.RecoveryOffset = 0
								// Reserve a real zero-offset attempt even when earlier
								// failures consumed the normal retry budget.
								queueItem.LoadAttempts = 0
							}
							// Increment load attempts for circuit breaker
							queueItem.LoadAttempts++

							log.Warnf("Load failed for %s (attempt %d/%d): %s",
								queueItem.Video.Title, queueItem.LoadAttempts, queueItem.MaxAttempts, errStr)

							// Check if we've exceeded max retry attempts
							if queueItem.LoadAttempts >= queueItem.MaxAttempts {
								// Remove item permanently after max retries
								p.removeItemByVideoID(*event.VideoID)

								var msg string
								if strings.Contains(errStr, "ffmpeg timed out") {
									msg = "❌ Permanently removed **" + queueItem.Video.Title + "** after " +
										strconv.Itoa(queueItem.MaxAttempts) + " failed attempts\n" +
										"It may be too long, try something shorter :)"
								} else {
									msg = "❌ Permanently removed **" + queueItem.Video.Title + "** after " +
										strconv.Itoa(queueItem.MaxAttempts) + " failed attempts"
								}

								if queueItem.Interaction != nil {
									followupReq = &discord.FollowUpRequest{
										Token:           queueItem.Interaction.InteractionToken,
										AppID:           queueItem.Interaction.AppID,
										UserID:          queueItem.Interaction.UserID,
										Content:         msg,
										GenerateContent: false,
									}
								}

								log.Infof("Removed %s from queue after %d failed load attempts",
									queueItem.Video.Title, queueItem.MaxAttempts)
							} else {
								// Check if this is a 403 error - refresh stream URL before retry
								if strings.Contains(errStr, "403 Forbidden") {
									retryTask = func() { p.refreshStreamForEpoch(queueItem, event.PlaybackEpoch) }
									return

								} else {
									// Retry - notify user we're retrying (non-403 errors)
									var msg string
									if strings.Contains(errStr, "ffmpeg timed out") {
										msg = "⚠️ Timeout loading **" + queueItem.Video.Title + "** (attempt " +
											strconv.Itoa(queueItem.LoadAttempts) + "/" + strconv.Itoa(queueItem.MaxAttempts) +
											"), retrying..."
									} else {
										msg = "⚠️ Error loading **" + queueItem.Video.Title + "** (attempt " +
											strconv.Itoa(queueItem.LoadAttempts) + "/" + strconv.Itoa(queueItem.MaxAttempts) +
											"), retrying..."
									}

									if queueItem.Interaction != nil {
										followupReq = &discord.FollowUpRequest{
											Token:           queueItem.Interaction.InteractionToken,
											AppID:           queueItem.Interaction.AppID,
											UserID:          queueItem.Interaction.UserID,
											Content:         msg,
											GenerateContent: false,
										}
									}
								}

								log.Infof("Retrying load for %s (attempt %d/%d)",
									queueItem.Video.Title, queueItem.LoadAttempts, queueItem.MaxAttempts)
							}
						}

						// Always try to play next, either the retried item or the next one if removed
						retryTask = func() { p.playNextForEpoch(event.PlaybackEpoch) }
					case audio.PlaybackLoading:
						log.Tracef("Loading %s", event.Event)
					default:
						log.Warnf("Unknown load event: %s", event.Event)
					}
				}()
				if followupReq != nil {
					p.sendLoadFollowup(followupReq)
				}
				if retryTask != nil {
					p.launchLoadRetryTask(retryTask)
				}
			case <-stop:
				return
			}
		}
	}()
}

func (p *GuildPlayer) listenForPlaybackEvents() {
	p.playbackListenerOnce.Do(p.startPlaybackEventListener)
}

func (p *GuildPlayer) startPlaybackEventListener() {
	log.Tracef("listening for playback events")
	stop := p.playbackListenerStop
	done := make(chan struct{})
	p.playbackListenerDone = done
	go func() {
		defer close(done)
		for {
			select {
			case event, ok := <-p.Player.Notifications:
				if !ok {
					return
				}
				if p.playbackEventReceived != nil {
					p.playbackEventReceived(event)
				}
				func() {
					p.playbackEventsMu.Lock()
					defer p.playbackEventsMu.Unlock()
					if p.playbackRecovering.Load() || event.PlaybackEpoch != p.playbackEpoch.Load() {
						return
					}
					if event.PlaybackInvocationID != 0 {
						if event.PlaybackInvocationID < p.activePlaybackInvocationID {
							return
						}
						if event.PlaybackInvocationID > p.activePlaybackInvocationID {
							p.activePlaybackInvocationID = event.PlaybackInvocationID
						}
					}
					log.Tracef("Playback event: %s", event.Event)
					videoID := event.VideoID
					var queueItem *GuildQueueItem
					if videoID != nil {
						queueItem, _ = p.findQueueItemByVideoID(*videoID)
					}

					switch event.Event {
					case audio.PlaybackPaused:
						sentry.AddBreadcrumb(&sentry.Breadcrumb{
							Category: "playback",
							Message:  "Playback paused",
							Level:    sentry.LevelInfo,
							Data: map[string]interface{}{
								"guild_id":   p.GuildID,
								"guild_name": p.cachedGuildName(),
							},
						})
						p.queueSpeakingIntentLocked(false, event.PlaybackEpoch)

						// Capture the item under its mutex; a later card publication
						// must not change which item this asynchronous update targets.
						p.nowPlayingMutex.Lock()
						item := p.nowPlayingCurrentItem
						p.nowPlayingMutex.Unlock()
						if item != nil {
							go func() {
								if err := p.updateNowPlayingCard(item); err != nil {
									log.Warnf("Failed to update paused state: %v", err)
								}
							}()
						}
					case audio.PlaybackResumed:
						sentry.AddBreadcrumb(&sentry.Breadcrumb{
							Category: "playback",
							Message:  "Playback resumed",
							Level:    sentry.LevelInfo,
							Data: map[string]interface{}{
								"guild_id":   p.GuildID,
								"guild_name": p.cachedGuildName(),
							},
						})
						p.queueSpeakingIntentLocked(true, event.PlaybackEpoch)

						// Capture the item under its mutex; a later card publication
						// must not change which item this asynchronous update targets.
						p.nowPlayingMutex.Lock()
						item := p.nowPlayingCurrentItem
						p.nowPlayingMutex.Unlock()
						if item != nil {
							go func() {
								if err := p.updateNowPlayingCard(item); err != nil {
									log.Warnf("Failed to update resumed state: %v", err)
								}
							}()
						}
					case audio.PlaybackSilenced:
						// A stop fade sends audio after a pause, which can make Discord
						// mark the bot speaking again. This terminal event is fenced by
						// epoch and invocation, then ordered with other speaking intents.
						p.queueSpeakingIntentLocked(false, event.PlaybackEpoch)
					case audio.PlaybackStopped:
						sentry.AddBreadcrumb(&sentry.Breadcrumb{
							Category: "playback",
							Message:  "Playback stopped",
							Level:    sentry.LevelInfo,
							Data: map[string]interface{}{
								"guild_id":   p.GuildID,
								"guild_name": p.cachedGuildName(),
							},
						})
						// Clear stale TTS and current/next state. The TTS watcher
						// will regenerate when PlaybackStarted fires again.
						p.playbackState.ClearNext()
						p.playbackState.ClearCurrent()
						p.queueSpeakingIntentLocked(false, event.PlaybackEpoch)

						// Stop now-playing updates
						p.stopNowPlayingUpdates()
						p.clearNowPlayingCard()
					case audio.PlaybackCompleted:
						sentry.AddBreadcrumb(&sentry.Breadcrumb{
							Category: "playback",
							Message:  "Playback completed",
							Level:    sentry.LevelInfo,
							Data: map[string]interface{}{
								"guild_id":   p.GuildID,
								"guild_name": p.cachedGuildName(),
								"video_id":   videoID,
							},
						})
						p.playbackState.ClearCurrent()
						p.queueSpeakingIntentLocked(false, event.PlaybackEpoch)

						// Stop now-playing updates
						p.stopNowPlayingUpdates()
						p.clearNowPlayingCard()

						// Loop current song if enabled
						p.currentItemMutex.RLock()
						currentItemForLoop := p.CurrentItem
						p.currentItemMutex.RUnlock()
						if p.IsLoopEnabled() && currentItemForLoop != nil {
							log.Debugf("Loop enabled, requeuing current song: %s", currentItemForLoop.Video.Title)
							newItem := &GuildQueueItem{
								Video:          currentItemForLoop.Video,
								ProbedDuration: currentItemForLoop.ProbedDuration,
								AddedAt:        time.Now(),
								LoadAttempts:   0,
								MaxAttempts:    3,
								Context:        sentryhelper.DetachFromTransaction(context.Background()),
								Commentary:     "",
								IsRadioPick:    false,
								Interaction:    nil,
								LoadResult:     nil,
								Stream:         nil,
							}
							p.Queue.Mutex.Lock()
							p.Queue.Items = append([]*GuildQueueItem{newItem}, p.Queue.Items...)
							p.Queue.Mutex.Unlock()
							select {
							case p.Queue.notifications <- QueueEvent{Type: EventAdd, Item: newItem}:
								log.Debugf("Loop requeue notified for guild %s: %s", p.GuildID, newItem.Video.Title)
							default:
								log.Warnf("Failed to notify loop requeue for guild %s: %s", p.GuildID, newItem.Video.Title)
							}
						}
						p.currentItemMutex.Lock()
						p.CurrentItem = nil
						p.currentItemMutex.Unlock()

						go p.playNextForEpoch(event.PlaybackEpoch)

						// If radio is enabled and queue is empty, auto-queue a similar song
						if p.IsRadioEnabled() && p.IsEmpty() && p.SongHistory.Len() > 0 {
							go p.tryQueueRadioSongForEpoch(event.PlaybackEpoch)
						}

						// If queue is still empty, radio is off, and announcements are enabled, play "no more songs" TTS.
						// Skip when radio is on since it will queue something.
						if p.IsEmpty() && !p.IsRadioEnabled() && p.GetAnnounceEnabled() && config.Config.Gemini.Enabled && tts.Get() != nil {
							announcementCtx, announcementCancel := p.contextForPlaybackEpoch(p.playerCtx)
							announcementEpoch := p.playbackEpoch.Load()
							go func() {
								defer announcementCancel()
								p.playNoMoreSongsMessageWithEpoch(announcementCtx, announcementEpoch)
							}()
						}
					case audio.PlaybackStarted:
						if queueItem != nil {
							log.Tracef("playback started for %s", queueItem.Video.Title)
							p.playbackState.SetCurrent(SongInfo{
								Title:       queueItem.Video.Title,
								VideoID:     queueItem.Video.VideoID,
								IsRadioPick: queueItem.IsRadioPick,
								QueuedBy:    queuedByUserID(queueItem),
								ChannelName: queueItem.Video.ChannelName,
							})
							p.currentItemMutex.Lock()
							p.CurrentItem = queueItem
							p.currentItemMutex.Unlock()
							go p.resolveCurrentQueuedByForEpoch(queueItem, event.PlaybackEpoch)
							sentry.AddBreadcrumb(&sentry.Breadcrumb{
								Category: "playback",
								Message:  "Playback started: " + queueItem.Video.Title,
								Level:    sentry.LevelInfo,
								Data: map[string]interface{}{
									"guild_id":   p.GuildID,
									"guild_name": p.cachedGuildName(),
									"video_id":   queueItem.Video.VideoID,
									"title":      queueItem.Video.Title,
								},
							})

							// Send now-playing card
							go p.sendNowPlayingCardForEpoch(queueItem, event.PlaybackEpoch)

							// Resolve Deezer metadata (BPM, genre, album art) in the background.
							// Best-effort: the now-playing card and DJ commentary render fine
							// without it, and pick up the enrichment on their next update once
							// this completes.
							if config.Config.Deezer.Enabled {
								go func(item *GuildQueueItem) {
									resolveCtx, resolveCancel := context.WithTimeout(context.Background(), 8*time.Second)
									defer resolveCancel()

									artist := ExtractArtist(item.Video.Title)
									title := extractTitlePart(item.Video.Title)
									meta := deezer.ResolveTrackMeta(resolveCtx, artist, title)
									if meta != nil {
										p.currentItemMutex.Lock()
										item.DeezerMeta = meta
										p.currentItemMutex.Unlock()

										log.WithFields(log.Fields{
											"module": "controller",
											"method": "deezerResolve",
											"song":   item.Video.Title,
											"bpm":    meta.BPM,
										}).Debug("Deezer metadata resolved")
									}
								}(queueItem)
							}

							// Record in song history for radio mode
							p.SongHistory.Add(SongHistoryEntry{
								VideoID:     queueItem.Video.VideoID,
								Title:       queueItem.Video.Title,
								ChannelName: queueItem.Video.ChannelName,
							})

							// Record play in database
							if p.DB != nil {
								userID := ""
								if queueItem.Interaction != nil {
									userID = queueItem.Interaction.UserID

								}
								url := "https://www.youtube.com/watch?v=" + queueItem.Video.VideoID
								go func(item *GuildQueueItem, url, userID string) {
									username := ""
									if userID != "" {
										username = p.DB.GetOrFetchUsername(p.GuildID, userID)
									}
									if err := p.DB.RecordPlay(p.GuildID, item.Video.VideoID, item.Video.Title, url, userID, username, 0); err != nil {
										log.Errorf("Failed to record play in database: %v", err)
									}
								}(queueItem, url, userID)
							}
						}
						p.queueSpeakingIntentLocked(true, event.PlaybackEpoch)
						// once a song starts playback, we can pop it from the queue
						p.popQueue()
						// Sync next song into PlaybackState for the TTS watcher.
						// This must happen after popQueue so the next item is correct.
						// SetNext triggers SignalRegen automatically.
						go p.syncNextFromQueueForEpoch(event.PlaybackEpoch)
						// if there are more songs in the queue, load the next one
						go p.loadNextForEpoch(event.PlaybackEpoch)

						// Pre-queue the next radio song NOW (not at PlaybackCompleted)
						// so it loads during playback and TTS has time to generate.
						if p.IsRadioEnabled() && p.IsEmpty() && p.SongHistory.Len() > 0 {
							go p.tryQueueRadioSongForEpoch(event.PlaybackEpoch)
						}
					case audio.PlaybackVoiceFailure:
						// The audio invocation may already have finished by the
						// time this is consumed. Do not rely on IsPlaying or clear
						// CurrentItem before the owned recovery snapshots it.
						go p.recoverVoiceForEpoch(event.PlaybackEpoch)
					case audio.PlaybackError:
						p.playbackState.ClearCurrent()
						p.currentItemMutex.Lock()
						p.CurrentItem = nil
						p.currentItemMutex.Unlock()
						p.queueSpeakingIntentLocked(false, event.PlaybackEpoch)

						err := event.Error

						// parse the error, if any
						if err != nil && *err != nil {
							log.Errorf("Error playing stream: %v", *err)
						}

						if queueItem == nil {
							log.Tracef("[playbackerror] queue item not found")
						} else {
							log.Tracef("[playbackerror] queue item: %q", queueItem.Video.Title)
						}

						// if we found a queue item, send a followup to the user notifying them of the error
						if queueItem != nil && queueItem.Interaction != nil {
							msg := "Something went wrong while playing " + queueItem.Video.Title

							go discord.UpdateMessage(&discord.FollowUpRequest{
								Token:   queueItem.Interaction.InteractionToken,
								AppID:   queueItem.Interaction.AppID,
								UserID:  queueItem.Interaction.UserID,
								Content: msg,
							})
						}

						go p.playNextForEpoch(event.PlaybackEpoch)
					default:
						log.Warnf("Unknown playback event: %s", event.Event)
					}
				}()
				if p.playbackEventProcessed != nil {
					p.playbackEventProcessed(event)
				}
			case <-stop:
				return
			}
		}
	}()
}

func (p *GuildPlayer) startIdleChecker() {
	p.voiceLifecycleMu.Lock()
	stop := p.idleCheckStop
	p.voiceLifecycleMu.Unlock()
	if stop == nil {
		return
	}
	go func() {
		interval := p.idleCheckInterval
		if interval <= 0 {
			interval = time.Minute
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		idleTimeout := time.Duration(config.Config.Options.IdleTimeoutMinutes) * time.Minute
		log.Debugf("Starting idle checker for guild %s with timeout: %v", p.GuildID, idleTimeout)

		for {
			select {
			case <-ticker.C:
				idleDuration := time.Since(p.lastActivityAt())
				if idleDuration >= idleTimeout {
					log.Infof("Guild %s has been idle for %v, disconnecting", p.GuildID, idleDuration)
					var message string
					textCh := p.GetLastTextChannelID()
					if textCh != "" {
						prompt := fmt.Sprintf("The bot has been idle in the voice channel for %d minutes with no activity, so it's disconnecting now", config.Config.Options.IdleTimeoutMinutes)
						// Use background context since this is from the idle checker goroutine
						message = gemini.GenerateResponse(context.Background(), prompt)

						if message == "" {
							message = fmt.Sprintf("Been sitting here idle for %d minutes with nothing to do. I'm out - let me know when you actually want to hear something.", config.Config.Options.IdleTimeoutMinutes)
						}
					}

					idleCtx, idleCancel := context.WithCancel(context.Background())
					go func() {
						select {
						case <-stop:
							idleCancel()
						case <-idleCtx.Done():
						}
					}()
					operation, acquired := p.acquireVoiceOperation(idleCtx, false)
					idleCancel()
					if !acquired {
						return
					}
					p.Queue.Mutex.Lock()
					stillIdle := time.Since(p.lastActivityAt()) >= idleTimeout && len(p.Queue.Items) == 0
					p.Queue.Mutex.Unlock()
					if !stillIdle || (p.Player != nil && p.Player.IsPlaying()) {
						p.releaseVoiceOperation(operation)
						continue
					}
					if p.afterIdleEmptyCheck != nil {
						p.afterIdleEmptyCheck()
					}
					if p.Player != nil {
						p.Player.Stop()
					}

					// Player.Stop() does not emit PlaybackStopped, so the
					// now-playing ticker won't self-terminate. Stop it explicitly.
					p.stopNowPlayingUpdates()
					p.clearNowPlayingCard()

					// Invalidate recovery before teardown so a delayed retry cannot
					// reconnect after this idle disconnect.
					p.invalidateVoiceRecovery()

					// Stop voice monitoring before cleanup
					p.stopVoiceConnectionMonitor()
					p.disconnectVoiceConnection(true)
					p.Clear()
					p.releaseVoiceOperation(operation)
					if textCh != "" && message != "" {
						_, err := p.Discord.ChannelMessageSend(textCh, message)
						if err != nil {
							log.Errorf("Failed to send idle disconnect message: %v", err)
						}
					}
					return
				}
			case <-stop:
				log.Debugf("Stopping idle checker for guild %s", p.GuildID)
				return
			}
		}
	}()
}

// stopIdleChecker closes the worker's stop channel so it is still canceled
// while the worker is outside its select (for example while generating a
// farewell). Reset installs a new channel only after this close completes.
func (p *GuildPlayer) stopIdleChecker() {
	p.voiceLifecycleMu.Lock()
	if p.idleCheckStop != nil {
		close(p.idleCheckStop)
		p.idleCheckStop = nil
	}
	p.voiceLifecycleMu.Unlock()
}

// ToggleRadio toggles radio mode for the guild and returns the new state.
// When enabled on an idle channel (nothing playing, queue empty, has history),
// immediately kicks off radio by queuing a song with a TTS announcement.
func (p *GuildPlayer) ToggleRadio() bool {
	p.radioMutex.Lock()
	p.RadioEnabled = !p.RadioEnabled
	enabled := p.RadioEnabled
	p.radioMutex.Unlock()

	if enabled && !p.Player.IsPlaying() && p.IsEmpty() {
		p.seedHistoryFromDB()
		if p.SongHistory.Len() > 0 {
			go p.startRadioMode()
		}
	}

	return enabled
}

// seedHistoryFromDB loads recent plays from the SQLite song_history table
// into the in-memory SongHistory ring buffer. Only runs when the buffer is
// empty (e.g. fresh bot restart). This lets radio mode work immediately
// without the user needing to queue songs first.
func (p *GuildPlayer) seedHistoryFromDB() {
	if p.SongHistory.Len() > 0 || p.DB == nil {
		return
	}
	records, err := p.DB.GetHistory(p.GuildID, 10)
	if err != nil {
		log.Errorf("Failed to seed song history from DB: %v", err)
		return
	}
	if len(records) == 0 {
		return
	}
	for i := len(records) - 1; i >= 0; i-- {
		p.SongHistory.Add(SongHistoryEntry{
			VideoID: records[i].VideoID,
			Title:   records[i].Title,
		})
	}
	log.Debugf("Seeded song history from DB with %d entries for guild %s", len(records), p.GuildID)
}

// IsRadioEnabled returns whether radio mode is on
func (p *GuildPlayer) IsRadioEnabled() bool {
	p.radioMutex.Lock()
	defer p.radioMutex.Unlock()
	return p.RadioEnabled
}

// SetRadioTheme sets a user-provided vibe/theme for radio song picking.
func (p *GuildPlayer) SetRadioTheme(theme string) {
	p.radioMutex.Lock()
	p.RadioTheme = theme
	p.RadioGenre = ""
	p.RadioArtistName = ""
	p.RadioArtistID = 0
	p.radioMutex.Unlock()
	p.clearCandidatePool()
}

// GetRadioTheme returns the current radio theme, empty if unset.
func (p *GuildPlayer) GetRadioTheme() string {
	p.radioMutex.Lock()
	defer p.radioMutex.Unlock()
	return p.RadioTheme
}

// ClearRadioTheme resets radio picking back to history-based mode.
func (p *GuildPlayer) ClearRadioTheme() {
	p.radioMutex.Lock()
	p.RadioTheme = ""
	p.RadioGenre = ""
	p.RadioArtistName = ""
	p.RadioArtistID = 0
	p.radioMutex.Unlock()
	p.clearCandidatePool()
}

// clearCandidatePool drops any buffered Deezer tracks left over from a
// previous genre/artist radio mode so a mode switch doesn't leak stale
// candidates from the old station/artist into the new one.
func (p *GuildPlayer) clearCandidatePool() {
	p.radioCandidatesMu.Lock()
	p.radioCandidatePool = nil
	p.radioCandidatesMu.Unlock()
}

// SetRadioGenre locks radio picking to a Deezer genre station, clearing any
// vibe/artist mode since only one radio mode can be active at a time.
func (p *GuildPlayer) SetRadioGenre(genre string) {
	p.radioMutex.Lock()
	p.RadioGenre = genre
	p.RadioTheme = ""
	p.RadioArtistName = ""
	p.RadioArtistID = 0
	p.radioMutex.Unlock()
	p.clearCandidatePool()
}

// SetRadioArtist locks radio picking to a resolved Deezer artist, clearing
// any vibe/genre mode since only one radio mode can be active at a time.
func (p *GuildPlayer) SetRadioArtist(name string, id int) {
	p.radioMutex.Lock()
	p.RadioArtistName = name
	p.RadioArtistID = id
	p.RadioTheme = ""
	p.RadioGenre = ""
	p.radioMutex.Unlock()
	p.clearCandidatePool()
}

// GetRadioGenre returns the current radio genre, empty if unset.
func (p *GuildPlayer) GetRadioGenre() string {
	p.radioMutex.Lock()
	defer p.radioMutex.Unlock()
	return p.RadioGenre
}

// GetRadioArtistID returns the current radio artist's Deezer ID, 0 if unset.
func (p *GuildPlayer) GetRadioArtistID() int {
	p.radioMutex.Lock()
	defer p.radioMutex.Unlock()
	return p.RadioArtistID
}

// GetRadioArtistName returns the current radio artist's name, empty if unset.
func (p *GuildPlayer) GetRadioArtistName() string {
	p.radioMutex.Lock()
	defer p.radioMutex.Unlock()
	return p.RadioArtistName
}

// ClearRadioMode resets radio picking back to history-based mode, clearing
// vibe, genre, and artist modes.
func (p *GuildPlayer) ClearRadioMode() {
	p.radioMutex.Lock()
	p.RadioTheme = ""
	p.RadioGenre = ""
	p.RadioArtistName = ""
	p.RadioArtistID = 0
	p.radioMutex.Unlock()
	p.clearCandidatePool()
}

func (p *GuildPlayer) ToggleLoop() bool {
	p.loopMutex.Lock()
	defer p.loopMutex.Unlock()
	p.LoopEnabled = !p.LoopEnabled
	return p.LoopEnabled
}

func (p *GuildPlayer) IsLoopEnabled() bool {
	p.loopMutex.RLock()
	defer p.loopMutex.RUnlock()
	return p.LoopEnabled
}

// ExtractArtist parses common YouTube music title formats to extract the artist name.
// Returns the artist if found, or the full title as fallback.
// Delegates to discord.ExtractArtistFromTitle — single source of truth.
func ExtractArtist(title string) string {
	return discord.ExtractArtistFromTitle(title)
}

// extractTitlePart strips common YouTube video-title suffixes (e.g. "(Official Video)")
// and, when the title follows the "Artist - Song" convention, returns just the song
// portion. Used to build a cleaner query for Deezer track search.
func extractTitlePart(videoTitle string) string {
	cleaned := videoTitle
	suffixes := []string{
		"(Official Video)", "(Official Music Video)", "(Official Audio)",
		"(Lyrics)", "(Lyric Video)", "(Audio)", "(Visualizer)",
		"[Official Video]", "[Official Music Video]", "[Official Audio]",
	}
	for _, suffix := range suffixes {
		cleaned = strings.Replace(cleaned, suffix, "", 1)
	}
	cleaned = strings.TrimSpace(cleaned)

	parts := strings.SplitN(cleaned, " - ", 2)
	if len(parts) == 2 {
		return strings.TrimSpace(parts[1])
	}
	return cleaned
}

// isRecentTitle returns true if the candidate title fuzzy-matches any entry in recentTitles.
// It checks containment both ways to catch "Artist - Song" vs "Song - Artist" ordering.
func isRecentTitle(candidate string, recentTitles []string) bool {
	c := strings.ToLower(candidate)
	for _, rt := range recentTitles {
		if strings.Contains(c, rt) || strings.Contains(rt, c) {
			return true
		}
	}
	return false
}

// startRadioMode is called when radio is toggled on while the bot is idle.
// It picks a song, generates a TTS announcement, then queues the song.
// The announcement is stored BEFORE queuing so play() finds it ready.
func (p *GuildPlayer) startRadioMode() {
	epoch := p.playbackEpoch.Load()
	// Claim a generation slot so Reset can invalidate us.
	p.radioStartMu.Lock()
	p.radioStartGen++
	myGen := p.radioStartGen
	p.radioStartMu.Unlock()

	// 1. Pick a song (blocks for Gemini + YouTube, 2-5s).
	picked := p.pickRadioSong()
	if picked == nil {
		return
	}

	// Re-check: user may have toggled radio off during the pick delay.
	if !p.IsRadioEnabled() {
		return
	}

	// 2. Generate TTS announcement BEFORE queuing, so it's ready when play() starts.
	if p.GetAnnounceEnabled() && config.Config.Gemini.Enabled && tts.Get() != nil {
		ctx := context.Background()
		scriptCtx, scriptCancel := context.WithTimeout(ctx, 10*time.Second)
		defer scriptCancel()
		script := gemini.GenerateDJScript(scriptCtx, gemini.DJScriptContext{
			Type:                gemini.AnnouncementRadioStart,
			NextSong:            picked.Title,
			NextChannelName:     picked.ChannelName,
			VoiceChannelMembers: p.getVoiceChannelMemberNames(),
		})
		if script != "" {
			ttsCtx, ttsCancel := context.WithTimeout(ctx, gemini.TTSTimeout)
			defer ttsCancel()
			audioBytes, err := tts.Get().Synthesize(ttsCtx, script, tts.ResolveVoice(p.GetAnnounceVoice()))
			if err != nil {
				log.Errorf("Radio start TTS generation failed: %v", err)
				sentry.CaptureException(err)
			} else {
				samples, convErr := audio.ConvertTTSToDiscord(audioBytes)
				if convErr != nil {
					log.Errorf("Radio start TTS conversion failed: %v", convErr)
					sentry.CaptureException(convErr)
				} else {
					p.radioStartMu.Lock()
					if myGen == p.radioStartGen {
						p.radioStartAnnouncement = &audio.TTSPlayback{Samples: samples}
						log.Infof("Radio start announcement generated for: %s", picked.Title)
					} else {
						log.Debugf("Radio start gen %d superseded, discarding", myGen)
					}
					p.radioStartMu.Unlock()
				}
			}
		}
	}

	// 3. NOW queue the song. The announcement is already stored, so play() will
	// find it when handleAdd triggers the load/play pipeline.
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	if p.playbackRecovering.Load() || p.playbackEpoch.Load() != epoch {
		return
	}
	p.enqueueRadioPick(picked)
}

// tryQueueRadioSong attempts to queue a radio song, but skips if another
// goroutine is already in-flight. Returns the queued song title, or "" if
// skipped or failed. Prevents double-queuing from concurrent PlaybackStarted
// and PlaybackCompleted triggers.
func (p *GuildPlayer) tryQueueRadioSong() string {
	return p.tryQueueRadioSongForEpoch(p.playbackEpoch.Load())
}

func (p *GuildPlayer) tryQueueRadioSongForEpoch(epoch uint64) string {
	if !p.radioQueueing.TryLock() {
		return ""
	}
	defer p.radioQueueing.Unlock()
	return p.queueRadioSongForEpoch(epoch)
}

// radioCandidate represents a single candidate song for radio auto-queue,
// gathered from one of several sources (YouTube Mix, Deezer artist radio,
// Gemini) and scored so the sources can be blended into one ranked pool.
type radioCandidate struct {
	Title    string
	Artist   string
	VideoID  string // set if from YouTube Mix or Gemini (already resolved)
	DeezerID int    // set if from Deezer (needs YouTube resolution)
	BPM      float64
	Score    int
	Source   string // "youtube-mix", "deezer", "gemini"
}

// scoreRadioCandidates sorts candidates by score descending, then applies a
// BPM-proximity bonus to the top 5 candidates (if BPM matching is enabled
// and we know the currently-playing track's BPM) and re-sorts.
func scoreRadioCandidates(candidates []radioCandidate, currentBPM float64, bpmEnabled bool) []radioCandidate {
	if len(candidates) == 0 {
		return candidates
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Score > candidates[j].Score
	})
	// Apply BPM bonus to top 5 only
	if bpmEnabled && currentBPM > 0 {
		limit := 5
		if len(candidates) < limit {
			limit = len(candidates)
		}
		for i := 0; i < limit; i++ {
			if candidates[i].BPM > 0 {
				diff := math.Abs(candidates[i].BPM - currentBPM)
				if diff <= 10 {
					candidates[i].Score += 2
				} else if diff <= 20 {
					candidates[i].Score += 1
				}
			}
		}
		sort.Slice(candidates, func(i, j int) bool {
			return candidates[i].Score > candidates[j].Score
		})
	}
	return candidates
}

// pickFromDeezerPool picks the next song for genre or artist radio mode from
// a buffered pool of Deezer tracks, refilling the pool from Deezer when it
// runs dry. Exactly one of genre/artistID should be set by the caller.
// Returns nil if Deezer has nothing left to offer or everything in the pool
// is a duplicate of recent/history plays.
func (p *GuildPlayer) pickFromDeezerPool(ctx context.Context, genre string, artistID int, historyIDs map[string]bool, recentTitles []string, logger *log.Entry) *youtube.VideoResponse {
	p.radioCandidatesMu.Lock()

	if len(p.radioCandidatePool) == 0 {
		p.radioCandidatesMu.Unlock()
		var tracks []deezer.Track
		if genre != "" {
			stations, err := deezer.SearchRadioStation(ctx, genre)
			if err == nil && len(stations) > 0 {
				tracks, _ = deezer.GetStationTracks(ctx, stations[0].ID)
			}
		} else if artistID > 0 {
			var err error
			tracks, err = deezer.GetArtistRadio(ctx, artistID)
			if err != nil || len(tracks) == 0 {
				related, relErr := deezer.GetRelatedArtists(ctx, artistID)
				if relErr == nil && len(related) > 0 {
					tracks, _ = deezer.GetArtistRadio(ctx, related[0].ID)
				}
			}
		}
		if len(tracks) == 0 {
			return nil
		}
		p.radioCandidatesMu.Lock()
		p.radioCandidatePool = tracks
	}

	// Work through the pool finding a viable candidate
	for len(p.radioCandidatePool) > 0 {
		t := p.radioCandidatePool[0]
		p.radioCandidatePool = p.radioCandidatePool[1:]
		p.radioCandidatesMu.Unlock()

		searchKey := strings.ToLower(t.Artist.Name + " - " + t.TitleShort)
		if isRecentTitle(searchKey, recentTitles) {
			p.radioCandidatesMu.Lock()
			continue
		}

		searchQuery := t.Artist.Name + " - " + t.TitleShort
		videos := youtube.Query(ctx, searchQuery)
		for i := range videos {
			if !historyIDs[videos[i].VideoID] && !isRecentTitle(videos[i].Title, recentTitles) {
				source := "genre:" + genre
				if artistID > 0 {
					source = "artist:" + p.GetRadioArtistName()
				}
				logger.Infof("Deezer pool picked: %s (source=%s)", videos[i].Title, source)
				return &videos[i]
			}
		}
		p.radioCandidatesMu.Lock()
	}

	p.radioCandidatesMu.Unlock()
	return nil
}

// pickRadioSong uses Gemini recommendations and YouTube search to find a song
// similar to recent listening history. Returns the picked video, or nil if
// nothing suitable was found. Does NOT queue the song.
func (p *GuildPlayer) pickRadioSong() *youtube.VideoResponse {
	logger := log.WithFields(log.Fields{
		"module":  "controller",
		"method":  "pickRadioSong",
		"guildID": p.GuildID,
	})

	if p.SongHistory.Len() == 0 {
		logger.Debug("no song history for radio, skipping")
		return nil
	}

	ctx := context.Background()

	sentry.AddBreadcrumb(&sentry.Breadcrumb{
		Category: "radio",
		Message:  "Radio auto-queuing triggered",
		Level:    sentry.LevelInfo,
		Data: map[string]interface{}{
			"guild_id":   p.GuildID,
			"guild_name": p.getGuildName(),
		},
	})

	recent := p.SongHistory.GetRecent(3)
	historyIDs := p.SongHistory.GetAllVideoIDs()

	recentForDedup := p.SongHistory.GetRecent(5)
	recentTitles := make([]string, 0, len(recentForDedup))
	for _, entry := range recentForDedup {
		recentTitles = append(recentTitles, strings.ToLower(entry.Title))
	}

	p.Queue.Mutex.Lock()
	for _, item := range p.Queue.Items {
		historyIDs[item.Video.VideoID] = true
	}
	p.Queue.Mutex.Unlock()

	// Merge guild-blocked videos so they are excluded from all radio candidate selection.
	if p.DB != nil {
		if blocked, err := p.DB.GetBlockedVideoIDs(p.GuildID); err == nil {
			for id := range blocked {
				historyIDs[id] = true
			}
		} else {
			logger.WithError(err).Warn("failed to fetch blocked video IDs for radio dedup")
		}
	}

	// Genre radio mode
	if genre := p.GetRadioGenre(); genre != "" && config.Config.Deezer.Enabled {
		picked := p.pickFromDeezerPool(ctx, genre, 0, historyIDs, recentTitles, logger)
		if picked != nil {
			return picked
		}
	}

	// Artist radio mode
	if artistID := p.GetRadioArtistID(); artistID > 0 && config.Config.Deezer.Enabled {
		picked := p.pickFromDeezerPool(ctx, "", artistID, historyIDs, recentTitles, logger)
		if picked != nil {
			return picked
		}
	}

	var query string
	var picked *youtube.VideoResponse
	var videos []youtube.VideoResponse

	theme := p.GetRadioTheme()

	if theme != "" {
		// Themed mode: YouTube Mix doesn't understand arbitrary vibes, so skip
		// it entirely and go straight to Gemini with the user-provided theme.
		if config.Config.Gemini.Enabled && len(recent) > 0 {
			songTitles := make([]string, len(recent))
			for i, song := range recent {
				songTitles[i] = song.Title
			}

			logger.Debugf("Requesting themed Gemini song recommendation for theme: %s", theme)
			query = gemini.GenerateThemedRecommendation(ctx, theme, songTitles)

			if query != "" {
				logger.Infof("Gemini recommended themed search query: %s", query)

				sentry.AddBreadcrumb(&sentry.Breadcrumb{
					Category: "radio",
					Message:  "Gemini generated themed recommendation query",
					Level:    sentry.LevelInfo,
					Data: map[string]interface{}{
						"guild_id": p.GuildID,
						"theme":    theme,
						"query":    query,
					},
				})

				videos = youtube.Query(ctx, query)
				if len(videos) > 0 {
					for i := range videos {
						if !historyIDs[videos[i].VideoID] && !isRecentTitle(videos[i].Title, recentTitles) {
							picked = &videos[i]
							break
						}
					}
				}
			} else {
				logger.Warn("Gemini themed recommendation returned empty query, falling back to direct theme search")
			}
		}

		// Themed fallback: search YouTube directly with the theme string.
		if picked == nil {
			logger.Debugf("Searching YouTube directly for theme: %s", theme)

			videos = youtube.Query(ctx, theme)
			if len(videos) == 0 {
				logger.Warn("radio: no YouTube results found for theme")
				return nil
			}

			for i := range videos {
				if !historyIDs[videos[i].VideoID] && !isRecentTitle(videos[i].Title, recentTitles) {
					picked = &videos[i]
					break
				}
			}
		}
	} else {
		// Blended mode: fetch YouTube Mix, Deezer artist radio, and a Gemini
		// recommendation in parallel, then score and merge the candidates
		// into one ranked pool. This makes Deezer a weighted signal rather
		// than a sequential fallback, and lets sources reinforce each other
		// (a track surfaced by two sources gets a convergence bonus).
		type fetchResult struct {
			youtubeVideos []youtube.VideoResponse
			deezerTracks  []deezer.Track
			geminiQuery   string
		}
		result := &fetchResult{}
		var wg sync.WaitGroup

		// YouTube Mix (use recent[0].VideoID as seed)
		if recent[0].VideoID != "" {
			wg.Add(1)
			go func() {
				defer wg.Done()
				fetchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				mixVideos, err := youtube.GetMixPlaylistVideos(fetchCtx, recent[0].VideoID)
				if err != nil {
					logger.Debugf("YouTube Mix failed: %v", err)
					return
				}
				result.youtubeVideos = mixVideos
			}()
		}

		// Deezer artist radio
		if config.Config.Deezer.Enabled {
			wg.Add(1)
			go func() {
				defer wg.Done()
				fetchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				artistName := ExtractArtist(recent[0].Title)
				artist, err := deezer.SearchArtist(fetchCtx, artistName)
				if err != nil || artist == nil {
					logger.Debugf("Deezer artist search failed for %q: %v", artistName, err)
					return
				}
				tracks, err := deezer.GetArtistRadio(fetchCtx, artist.ID)
				if err != nil {
					logger.Debugf("Deezer artist radio failed: %v", err)
					return
				}
				result.deezerTracks = tracks
			}()
		}

		// Gemini recommendation
		if config.Config.Gemini.Enabled && len(recent) >= 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				fetchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				songTitles := make([]string, len(recent))
				for i, song := range recent {
					songTitles[i] = song.Title
				}
				result.geminiQuery = gemini.GenerateSongRecommendation(fetchCtx, songTitles)
			}()
		}

		wg.Wait()

		// Build candidate pool with scores
		var candidates []radioCandidate

		// YouTube Mix candidates (score: 2)
		for _, v := range result.youtubeVideos {
			if historyIDs[v.VideoID] || isRecentTitle(v.Title, recentTitles) {
				continue
			}
			candidates = append(candidates, radioCandidate{
				Title:   v.Title,
				Artist:  ExtractArtist(v.Title),
				VideoID: v.VideoID,
				Score:   2,
				Source:  "youtube-mix",
			})
		}

		// Deezer candidates (score: 3, convergence bonus: +1)
		for _, t := range result.deezerTracks {
			searchKey := strings.ToLower(t.Artist.Name + " - " + t.TitleShort)
			if isRecentTitle(searchKey, recentTitles) {
				continue
			}
			candidate := radioCandidate{
				Title:    t.TitleShort,
				Artist:   t.Artist.Name,
				DeezerID: t.ID,
				Score:    3,
				Source:   "deezer",
			}
			// Convergence check: if this track also appears in YouTube Mix, bonus
			for i := range candidates {
				if candidates[i].Source == "youtube-mix" && strings.Contains(
					strings.ToLower(candidates[i].Title), strings.ToLower(t.TitleShort),
				) {
					candidates[i].Score += 1
					candidate.Score += 1
					break
				}
			}
			candidates = append(candidates, candidate)
		}

		// Gemini candidate (score: 1) - resolve to video first
		var geminiResolved []youtube.VideoResponse
		if result.geminiQuery != "" {
			logger.Infof("Gemini recommended search query: %s", result.geminiQuery)

			sentry.AddBreadcrumb(&sentry.Breadcrumb{
				Category: "radio",
				Message:  "Gemini generated recommendation query",
				Level:    sentry.LevelInfo,
				Data: map[string]interface{}{
					"guild_id": p.GuildID,
					"query":    result.geminiQuery,
				},
			})

			geminiResolved = youtube.Query(ctx, result.geminiQuery)
			for _, v := range geminiResolved {
				if historyIDs[v.VideoID] || isRecentTitle(v.Title, recentTitles) {
					continue
				}
				candidate := radioCandidate{
					Title:   v.Title,
					Artist:  ExtractArtist(v.Title),
					VideoID: v.VideoID,
					Score:   1,
					Source:  "gemini",
				}
				// Boost if matches a Deezer track
				for i := range candidates {
					if candidates[i].Source == "deezer" && strings.Contains(
						strings.ToLower(v.Title), strings.ToLower(candidates[i].Title),
					) {
						candidates[i].Score += 1
						candidate.Score += 1
						break
					}
				}
				candidates = append(candidates, candidate)
				break // only first valid Gemini result
			}
		}

		// Get current BPM for scoring
		var currentBPM float64
		p.currentItemMutex.RLock()
		if p.CurrentItem != nil && p.CurrentItem.DeezerMeta != nil {
			currentBPM = p.CurrentItem.DeezerMeta.BPM
		}
		p.currentItemMutex.RUnlock()

		// Score and sort candidates (initial pass without BPM data)
		candidates = scoreRadioCandidates(candidates, currentBPM, false)

		// Fetch BPM for top 5 Deezer candidates to enable tempo-aware re-ranking
		if config.Config.Deezer.BPMMatching && currentBPM > 0 && config.Config.Deezer.Enabled {
			fetched := 0
			for i := range candidates {
				if fetched >= 5 {
					break
				}
				if candidates[i].DeezerID > 0 && candidates[i].BPM == 0 {
					bpmCtx, bpmCancel := context.WithTimeout(ctx, 2*time.Second)
					detail, err := deezer.GetTrack(bpmCtx, candidates[i].DeezerID)
					bpmCancel()
					if err == nil && detail.BPM > 0 {
						candidates[i].BPM = detail.BPM
					}
					fetched++
				}
			}
			// Re-score with BPM data now populated
			candidates = scoreRadioCandidates(candidates, currentBPM, true)
		}

		// Build lookup map for resolved videos
		resolvedVideos := make(map[string]youtube.VideoResponse)
		for _, v := range result.youtubeVideos {
			resolvedVideos[v.VideoID] = v
		}
		for _, v := range geminiResolved {
			resolvedVideos[v.VideoID] = v
		}

		// Pick highest-scored candidate
		for _, c := range candidates {
			if c.VideoID != "" {
				if v, ok := resolvedVideos[c.VideoID]; ok {
					vCopy := v
					picked = &vCopy
				}
			} else {
				// Deezer track: resolve via YouTube search
				searchQuery := c.Artist + " - " + c.Title
				videos = youtube.Query(ctx, searchQuery)
				for i := range videos {
					if !historyIDs[videos[i].VideoID] && !isRecentTitle(videos[i].Title, recentTitles) {
						picked = &videos[i]
						break
					}
				}
			}
			if picked != nil {
				logger.Infof("Radio picked: %s (source=%s, score=%d)", picked.Title, c.Source, c.Score)
				break
			}
		}

		// Legacy fallback if blending produced nothing
		if picked == nil {
			logger.Debug("Blended candidate pool produced nothing, using fallback legacy search method")

			idx := rand.Intn(len(recent))
			artist := ExtractArtist(recent[idx].Title)
			query = artist + " music"

			logger.Infof("Radio searching for: %s", query)

			videos = youtube.Query(ctx, query)
			if len(videos) == 0 {
				logger.Warn("radio: no YouTube results found")
				return nil
			}

			for i := range videos {
				if !historyIDs[videos[i].VideoID] && !isRecentTitle(videos[i].Title, recentTitles) {
					picked = &videos[i]
					break
				}
			}

			if picked == nil {
				logger.Info("radio: all search results already in history, trying broader query")
				fallbackIdx := (idx + 1) % len(recent)
				fallbackArtist := ExtractArtist(recent[fallbackIdx].Title)
				fallbackQuery := fallbackArtist + " songs"

				videos = youtube.Query(ctx, fallbackQuery)
				for i := range videos {
					if !historyIDs[videos[i].VideoID] && !isRecentTitle(videos[i].Title, recentTitles) {
						picked = &videos[i]
						break
					}
				}
			}
		}
	}

	if picked == nil {
		logger.Warn("radio: could not find a non-duplicate song")
		return nil
	}

	logger.Infof("Radio picked: %s", picked.Title)
	return picked
}

// enqueueRadioPick queues a previously picked radio song and sends the text
// channel announcement. Separated from pickRadioSong so callers can do work
// (like generating TTS) between picking and queueing.
func (p *GuildPlayer) enqueueRadioPick(picked *youtube.VideoResponse) {
	sentry.AddBreadcrumb(&sentry.Breadcrumb{
		Category: "radio",
		Message:  "Radio auto-queued: " + picked.Title,
		Level:    sentry.LevelInfo,
		Data: map[string]interface{}{
			"guild_id":   p.GuildID,
			"guild_name": p.cachedGuildName(),
			"video_id":   picked.VideoID,
			"title":      picked.Title,
		},
	})

	if textCh := p.GetLastTextChannelID(); textCh != "" && p.Discord != nil {
		msg := "📻 **Radio:** queued **" + picked.Title + "**"
		go func() {
			if _, err := p.Discord.ChannelMessageSend(textCh, msg); err != nil {
				log.Errorf("Failed to send radio announcement: %v", err)
			}
		}()
	}

	p.Add(context.Background(), *picked, "", "", "", nil, true)
}

// queueRadioSong picks and queues a radio song in one step.
// Used by the normal playback flow (PlaybackStarted, PlaybackCompleted, Skip).
func (p *GuildPlayer) queueRadioSong() string {
	return p.queueRadioSongForEpoch(p.playbackEpoch.Load())
}

func (p *GuildPlayer) queueRadioSongForEpoch(epoch uint64) string {
	picked := p.pickRadioSong()
	if picked == nil {
		return ""
	}
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	if p.playbackRecovering.Load() || p.playbackEpoch.Load() != epoch {
		return ""
	}
	p.enqueueRadioPick(picked)
	return picked.Title
}

func (p *GuildPlayer) Add(ctx context.Context, video youtube.VideoResponse, userID string, interactionToken string, appID string, fallbackVideos []youtube.VideoResponse, isRadioPick ...bool) {
	queueContext := sentryhelper.DetachFromTransaction(ctx)
	item, notificationFull := func() (*GuildQueueItem, bool) {
		p.Queue.Mutex.Lock()
		defer p.Queue.Mutex.Unlock()
		item := p.insertQueueItemLocked(queueContext, video, userID, interactionToken, appID, fallbackVideos, isRadioPick...)
		return item, !p.tryNotifyQueueAdd(item)
	}()
	if notificationFull {
		p.reportQueueNotificationOverflow(ctx, item)
	}
}

// EnsureVoiceReady is retained for source compatibility with early callers.
//
// Deprecated: use PrepareQueueAdmission, whose name reflects the app-owned
// insertion contract and makes no SDK transport-readiness claim.
func (p *GuildPlayer) EnsureVoiceReady(userID string) (VoiceReadinessToken, error) {
	return p.PrepareQueueAdmission(userID)
}

// AddWithAdmission admits one queue item only while the supplied controller
// lifecycle token still matches the guild's app-owned channel/generation
// state. Acceptance is linearized at insertion; a later Reset may clear the
// accepted item. Accepted does not attest to Discord transport readiness.
func (p *GuildPlayer) AddWithAdmission(ctx context.Context, token QueueAdmissionToken, video youtube.VideoResponse, userID string, interactionToken string, appID string, fallbackVideos []youtube.VideoResponse, isRadioPick ...bool) EnqueueResult {
	queueContext := sentryhelper.DetachFromTransaction(ctx)
	result, item, notificationFull := func() (EnqueueResult, *GuildQueueItem, bool) {
		if token.connection == nil {
			return EnqueueResult{Rejection: EnqueueRejectedStaleAdmission}, nil, false
		}
		p.voiceLifecycleMu.Lock()
		resetting := p.resetInProgress
		p.voiceLifecycleMu.Unlock()
		if resetting {
			return EnqueueResult{Rejection: EnqueueRejectedResetInProgress}, nil, false
		}
		p.playbackEventsMu.Lock()
		defer p.playbackEventsMu.Unlock()
		p.voiceLifecycleMu.Lock()
		defer p.voiceLifecycleMu.Unlock()
		if p.resetInProgress {
			return EnqueueResult{Rejection: EnqueueRejectedResetInProgress}, nil, false
		}
		if !p.queueAdmissionTokenValidLocked(token, userID) {
			return EnqueueResult{Rejection: EnqueueRejectedStaleAdmission}, nil, false
		}
		p.Queue.Mutex.Lock()
		defer p.Queue.Mutex.Unlock()
		item := p.insertQueueItemLocked(queueContext, video, userID, interactionToken, appID, fallbackVideos, isRadioPick...)
		return EnqueueResult{Accepted: true}, item, !p.tryNotifyQueueAdd(item)
	}()
	if notificationFull {
		p.reportQueueNotificationOverflow(ctx, item)
	}
	return result
}

// AddWithReadiness is retained for source compatibility with early callers.
// It admits based only on controller-owned lifecycle state and does not prove
// SDK transport readiness.
//
// Deprecated: use AddWithAdmission.
func (p *GuildPlayer) AddWithReadiness(ctx context.Context, token VoiceReadinessToken, video youtube.VideoResponse, userID string, interactionToken string, appID string, fallbackVideos []youtube.VideoResponse, isRadioPick ...bool) EnqueueResult {
	return p.AddWithAdmission(ctx, token, video, userID, interactionToken, appID, fallbackVideos, isRadioPick...)
}

// queueAdmissionTokenValidLocked requires playbackEventsMu and
// voiceLifecycleMu. It performs no network I/O and reads no SDK transport
// readiness fields.
func (p *GuildPlayer) queueAdmissionTokenValidLocked(token QueueAdmissionToken, userID string) bool {
	if token.owner != p || token.guildID != p.GuildID || token.userID != userID || token.channelID == "" || token.requestedChannelID == "" || token.generation != p.voiceLifecycleGeneration || token.playbackEpoch != p.playbackEpoch.Load() || p.resetInProgress || p.voiceRecoveryActive || p.voiceOperation != nil || p.playbackRecovering.Load() {
		return false
	}
	p.VoiceChannelMutex.RLock()
	vc := p.VoiceConnection
	storedChannel := p.VoiceChannelID
	p.VoiceChannelMutex.RUnlock()
	if vc == nil || vc != token.connection || storedChannel == nil || *storedChannel != token.channelID {
		return false
	}
	return true
}

// insertQueueItemLocked inserts a queue item using the existing priority rule.
// The caller holds Queue.Mutex.
func (p *GuildPlayer) insertQueueItemLocked(ctx context.Context, video youtube.VideoResponse, userID string, interactionToken string, appID string, fallbackVideos []youtube.VideoResponse, isRadioPick ...bool) *GuildQueueItem {
	p.MarkActivity()

	// Check if this is a radio pick (optional parameter)
	radioPick := false
	if len(isRadioPick) > 0 {
		radioPick = isRadioPick[0]
	}

	item := &GuildQueueItem{
		Video:       video,
		AddedAt:     time.Now(),
		streamReady: make(chan struct{}), // closed by handleAdd when Stream URL is ready
		Interaction: &GuildQueueItemInteraction{
			UserID:           userID,
			InteractionToken: interactionToken,
			AppID:            appID,
		},
		LoadAttempts:   0,
		MaxAttempts:    3, // Circuit breaker: max 3 attempts per item
		FallbackVideos: fallbackVideos,
		// Detach from original transaction since load/playback happens later.
		// The hub is preserved for breadcrumb isolation.
		Context:     sentryhelper.DetachFromTransaction(ctx),
		IsRadioPick: radioPick,
	}

	// Priority insertion: user-queued songs go before radio-queued songs
	insertIdx := len(p.Queue.Items)
	if !radioPick {
		// User song: insert before first radio pick (if any)
		for i, qitem := range p.Queue.Items {
			if qitem.IsRadioPick {
				insertIdx = i
				break
			}
		}
	}
	// Radio songs always append to end (insertIdx = len already)

	// Insert at calculated position using slice idiom
	if insertIdx == len(p.Queue.Items) {
		// Append to end (common case for radio or empty queue)
		p.Queue.Items = append(p.Queue.Items, item)
	} else {
		// Insert in middle (user song jumping ahead of radio songs)
		p.Queue.Items = append(p.Queue.Items[:insertIdx], append([]*GuildQueueItem{item}, p.Queue.Items[insertIdx:]...)...)
	}
	return item
}

func (p *GuildPlayer) tryNotifyQueueAdd(item *GuildQueueItem) bool {
	select {
	case p.Queue.notifications <- QueueEvent{
		Type: EventAdd,
		Item: item,
	}:
		return true
	default:
		return false
	}
}

func (p *GuildPlayer) reportQueueNotificationOverflow(ctx context.Context, item *GuildQueueItem) {
	// Preserve the kick even when the listener's buffer is full. handleAdd
	// rechecks membership after the queue lock is released.
	go p.handleAdd(QueueEvent{Type: EventAdd, Item: item})
	msg := "Queue notifications channel is full for guild " + p.GuildID
	sentryhelper.CaptureMessage(ctx, msg)
	log.Warn(msg)
}

func (p *GuildPlayer) Remove(index int) string {
	p.Queue.Mutex.Lock()

	if len(p.Queue.Items) == 0 {
		p.Queue.Mutex.Unlock()
		return ""
	}

	if index < 1 || index > len(p.Queue.Items) {
		p.Queue.Mutex.Unlock()
		return ""
	}

	removed := p.Queue.Items[index-1]
	// Clear LoadResult before removing to allow GC to reclaim memory
	if removed != nil && removed.LoadResult != nil {
		removed.LoadResult = nil
	}
	copy(p.Queue.Items[index-1:], p.Queue.Items[index:])
	p.Queue.Items[len(p.Queue.Items)-1] = nil // Clear trailing reference
	p.Queue.Items = p.Queue.Items[:len(p.Queue.Items)-1]

	// Snapshot next info before releasing queue lock so PlaybackState
	// is updated without nesting two mutexes.
	var nextTitle, nextVideoID, nextChannelName, nextUserID string
	var nextIsRadioPick, hasNext bool
	if len(p.Queue.Items) > 0 {
		hasNext = true
		nextTitle = p.Queue.Items[0].Video.Title
		nextVideoID = p.Queue.Items[0].Video.VideoID
		nextChannelName = p.Queue.Items[0].Video.ChannelName
		nextIsRadioPick = p.Queue.Items[0].IsRadioPick
		if p.Queue.Items[0].Interaction != nil {
			nextUserID = p.Queue.Items[0].Interaction.UserID
		}
	}
	p.Queue.Mutex.Unlock()

	// Only update PlaybackState if the next song actually changed.
	// Removing song #3 from a 5-song queue doesn't affect the transition.
	currentNext := p.playbackState.Next()
	if hasNext {
		if currentNext != nil && currentNext.VideoID == nextVideoID {
			return removed.Video.Title
		}
		queuedBy := ""
		if nextUserID != "" && p.DB != nil {
			queuedBy = p.DB.GetOrFetchUsername(p.GuildID, nextUserID)
		}
		p.playbackState.SetNext(&SongInfo{
			Title:       nextTitle,
			VideoID:     nextVideoID,
			IsRadioPick: nextIsRadioPick,
			QueuedBy:    queuedBy,
			ChannelName: nextChannelName,
		})
	} else if currentNext != nil {
		p.playbackState.ClearNext()
	}

	if removed == nil {
		return ""
	}
	return removed.Video.Title
}

func (p *GuildPlayer) Skip() {
	p.MarkActivity()

	select {
	case p.Queue.notifications <- QueueEvent{Type: EventSkip}:
	default:
		msg := "Queue notifications channel is full for guild " + p.GuildID
		sentry.CaptureMessage(msg)
		log.Warn(msg)
	}
}

func (p *GuildPlayer) Clear() {
	p.Queue.Mutex.Lock()
	p.Queue.Items = []*GuildQueueItem{}
	select {
	case p.Queue.notifications <- QueueEvent{Type: EventClear}:
	default:
		msg := "Queue notifications channel is full for guild " + p.GuildID
		sentry.CaptureMessage(msg)
		log.Warn(msg)
	}
	p.Queue.Mutex.Unlock()

	// Update PlaybackState outside the queue lock.
	// ClearNext triggers SignalRegen automatically.
	p.playbackState.ClearNext()
}

func (p *GuildPlayer) IsEmpty() bool {
	p.Queue.Mutex.Lock()
	defer p.Queue.Mutex.Unlock()
	return len(p.Queue.Items) == 0
}

func (p *GuildPlayer) Shuffle() int {
	p.Queue.Mutex.Lock()

	if len(p.Queue.Items) <= 1 {
		p.Queue.Mutex.Unlock()
		return len(p.Queue.Items)
	}

	// Shuffle only affects queued songs; currently playing song (if any) is not in queue
	rand.Shuffle(len(p.Queue.Items), func(i, j int) {
		p.Queue.Items[i], p.Queue.Items[j] = p.Queue.Items[j], p.Queue.Items[i]
	})

	// Snapshot next info before releasing queue lock.
	var nextTitle, nextVideoID, nextChannelName string
	var nextIsRadioPick bool
	if len(p.Queue.Items) > 0 {
		nextTitle = p.Queue.Items[0].Video.Title
		nextVideoID = p.Queue.Items[0].Video.VideoID
		nextChannelName = p.Queue.Items[0].Video.ChannelName
		nextIsRadioPick = p.Queue.Items[0].IsRadioPick
	}
	n := len(p.Queue.Items)
	p.Queue.Mutex.Unlock()

	// Update PlaybackState outside the queue lock.
	// SetNext triggers SignalRegen automatically.
	p.playbackState.SetNext(&SongInfo{
		Title:       nextTitle,
		VideoID:     nextVideoID,
		IsRadioPick: nextIsRadioPick,
		ChannelName: nextChannelName,
	})

	return n
}

// startVoiceConnectionMonitor starts a goroutine to monitor voice connection health
func (p *GuildPlayer) startVoiceConnectionMonitor() {
	// Stop any existing monitor
	p.stopVoiceConnectionMonitor()

	p.voiceLifecycleMu.Lock()
	stop := make(chan struct{})
	p.voiceMonitorStop = stop
	generation := p.voiceLifecycleGeneration
	p.VoiceChannelMutex.RLock()
	vc := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	p.voiceLifecycleMu.Unlock()

	p.runVoiceConnectionMonitor(stop, generation, vc)
}

// startVoiceConnectionMonitorForGeneration starts a monitor only if the join
// that published the connection is still current. Reset and a later user join
// both advance the generation before stopping the old monitor.
func (p *GuildPlayer) startVoiceConnectionMonitorForGeneration(generation uint64) {
	p.voiceLifecycleMu.Lock()
	if generation != p.voiceLifecycleGeneration || !p.voiceRecoveryEnabled {
		p.voiceLifecycleMu.Unlock()
		return
	}
	if p.voiceMonitorStop != nil {
		close(p.voiceMonitorStop)
		p.voiceMonitorStop = nil
	}
	stop := make(chan struct{})
	p.voiceMonitorStop = stop
	p.VoiceChannelMutex.RLock()
	vc := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	p.voiceLifecycleMu.Unlock()

	p.runVoiceConnectionMonitor(stop, generation, vc)
}

func (p *GuildPlayer) runVoiceConnectionMonitor(stop <-chan struct{}, generation uint64, expectedVC *discordgo.VoiceConnection) {
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				p.voiceLifecycleMu.Lock()
				ownsMonitor := p.voiceMonitorStop == stop && p.voiceLifecycleGeneration == generation && p.voiceRecoveryEnabled && !p.resetInProgress
				p.voiceLifecycleMu.Unlock()
				if !ownsMonitor {
					return
				}
				p.VoiceChannelMutex.RLock()
				vc := p.VoiceConnection
				p.VoiceChannelMutex.RUnlock()
				if vc != nil && vc == expectedVC {
					// Check if connection is in a failed state
					vc.RLock()
					ready := vc.Ready
					vc.RUnlock()
					if !ready {
						log.Warnf("Voice connection not ready for guild %s", p.GuildID)

						// IsPlaying() is true even when paused (silence loop still runs),
						// so we guard with !IsPaused() to avoid reconnecting when the user
						// intentionally disconnected us while paused.
						if p.Player != nil && p.Player.IsPlaying() && !p.Player.IsPaused() {
							log.Infof("Attempting voice connection recovery for guild %s", p.GuildID)
							p.attemptVoiceRecoveryForMonitor(generation, stop, vc)
						}
					}
				}
			}
		}
	}()
}

func (p *GuildPlayer) attemptVoiceRecoveryForMonitor(generation uint64, stop <-chan struct{}, expectedVC *discordgo.VoiceConnection) {
	p.voiceLifecycleMu.Lock()
	if p.resetInProgress || p.voiceMonitorStop != stop || p.voiceLifecycleGeneration != generation || !p.voiceRecoveryEnabled || p.voiceRecoveryCtx == nil || p.voiceRecoveryActive || p.reconnectAttempts >= p.maxReconnectAttempts {
		p.voiceLifecycleMu.Unlock()
		return
	}
	p.VoiceChannelMutex.RLock()
	currentVC := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	if currentVC != expectedVC {
		p.voiceLifecycleMu.Unlock()
		return
	}
	p.voiceRecoveryActive = true
	p.voiceLifecycleGeneration++
	p.reconnectAttempts++
	ctx := p.voiceRecoveryCtx
	p.voiceLifecycleMu.Unlock()
	p.runVoiceRecovery(ctx)
	p.voiceLifecycleMu.Lock()
	monitorStillNeeded := p.voiceRecoveryEnabled && !p.resetInProgress
	currentGeneration := p.voiceLifecycleGeneration
	p.voiceLifecycleMu.Unlock()
	if monitorStillNeeded {
		p.startVoiceConnectionMonitorForGeneration(currentGeneration)
	}
}

// stopVoiceConnectionMonitor stops the voice connection monitoring goroutine
func (p *GuildPlayer) stopVoiceConnectionMonitor() {
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	if p.voiceMonitorStop == nil {
		return
	}
	close(p.voiceMonitorStop)
	p.voiceMonitorStop = nil
}

// attemptVoiceRecovery attempts to recover from a failed voice connection
func (p *GuildPlayer) attemptVoiceRecovery() {
	ctx, ok := p.beginVoiceRecovery()
	if !ok {
		return
	}
	p.runVoiceRecovery(ctx)
}

// beginVoiceRecovery admits one recovery sequence at a time. Its context is
// invalidated by Reset and idle cleanup, which also prevents delayed retries
// from becoming a new recovery sequence.
func (p *GuildPlayer) beginVoiceRecovery() (context.Context, bool) {
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	if !p.voiceRecoveryEnabled || p.voiceRecoveryCtx == nil || p.voiceRecoveryActive || p.reconnectAttempts >= p.maxReconnectAttempts {
		return nil, false
	}
	p.voiceRecoveryActive = true
	p.voiceLifecycleGeneration++
	p.reconnectAttempts++
	return p.voiceRecoveryCtx, true
}

func (p *GuildPlayer) nextVoiceRecoveryAttempt(ctx context.Context) (int, bool) {
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	if !p.ownsVoiceRecoveryLocked(ctx) || p.reconnectAttempts >= p.maxReconnectAttempts {
		return 0, false
	}
	p.reconnectAttempts++
	return p.reconnectAttempts, true
}

func (p *GuildPlayer) finishVoiceRecovery(ctx context.Context) {
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	if p.ownsVoiceRecoveryLocked(ctx) {
		p.voiceRecoveryActive = false
	}
}

// beginResetLifecycle closes both playback and enqueue admission before Reset
// starts cancellation or teardown. No Discord/network operation runs while
// these locks are held.
func (p *GuildPlayer) beginResetLifecycle() chan struct{} {
	var owner chan struct{}
	for {
		p.voiceLifecycleMu.Lock()
		if p.resetInProgress {
			done := p.resetDone
			p.voiceLifecycleMu.Unlock()
			if done != nil {
				<-done
			}
			continue
		}
		p.resetInProgress = true
		owner = make(chan struct{})
		p.resetDone = owner
		p.voiceLifecycleMu.Unlock()
		break
	}
	p.playbackEventsMu.Lock()
	p.voiceLifecycleMu.Lock()
	p.invalidatePlaybackEpochLocked()
	p.invalidateVoiceRecoveryLocked()
	p.voiceLifecycleGeneration++
	p.voiceLifecycleMu.Unlock()
	p.playbackEventsMu.Unlock()
	return owner
}

func (p *GuildPlayer) endResetLifecycle(owner chan struct{}) {
	p.voiceLifecycleMu.Lock()
	if owner != nil && p.resetDone == owner {
		p.resetDone = nil
		p.resetInProgress = false
		close(owner)
	}
	p.voiceLifecycleMu.Unlock()
}

func (p *GuildPlayer) invalidateVoiceRecovery() {
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	p.invalidatePlaybackEpochLocked()
	p.invalidateVoiceRecoveryLocked()
	p.voiceLifecycleGeneration++
}

func (p *GuildPlayer) beginUserVoiceJoinForReadiness() (uint64, bool) {
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	if p.resetInProgress {
		return p.voiceLifecycleGeneration, false
	}
	p.invalidatePlaybackEpochLocked()
	p.invalidateVoiceRecoveryLocked()
	p.voiceLifecycleGeneration++
	return p.voiceLifecycleGeneration, true
}

func (p *GuildPlayer) invalidateVoiceRecoveryLocked() {
	if p.voiceRecoveryCancel != nil {
		p.voiceRecoveryCancel()
	}
	p.voiceRecoveryCtx = nil
	p.voiceRecoveryCancel = nil
	p.voiceRecoveryActive = false
	p.voiceRecoveryEnabled = false
	p.reconnectAttempts = 0
}

// beginUserVoiceJoin invalidates any recovery and returns the generation that
// is allowed to publish this user-directed join after its network work ends.
func (p *GuildPlayer) beginUserVoiceJoin() uint64 {
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	p.invalidatePlaybackEpochLocked()
	p.invalidateVoiceRecoveryLocked()
	p.voiceLifecycleGeneration++
	return p.voiceLifecycleGeneration
}

// publishUserVoiceJoin atomically verifies a user join's generation, publishes
// its connection, and enables the recovery generation. No network I/O occurs
// while either mutex is held.
func (p *GuildPlayer) publishUserVoiceJoin(generation uint64, vc *discordgo.VoiceConnection, channelID string, joinedAt time.Time) bool {
	_, published := p.publishUserVoiceJoinInternal(generation, vc, channelID, joinedAt, "")
	return published
}

func (p *GuildPlayer) publishUserVoiceJoinWithAdmission(generation uint64, vc *discordgo.VoiceConnection, channelID string, joinedAt time.Time, userID string) (QueueAdmissionToken, bool) {
	return p.publishUserVoiceJoinInternal(generation, vc, channelID, joinedAt, userID)
}

func (p *GuildPlayer) publishUserVoiceJoinInternal(generation uint64, vc *discordgo.VoiceConnection, channelID string, joinedAt time.Time, userID string) (QueueAdmissionToken, bool) {
	if vc == nil {
		return QueueAdmissionToken{}, false
	}
	// The operation owner validates the join result before publication. This
	// publication only records controller-owned state and does not claim the
	// SDK object proves current transport attachment.
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	if p.resetInProgress || generation != p.voiceLifecycleGeneration {
		return QueueAdmissionToken{}, false
	}

	p.VoiceChannelMutex.Lock()
	p.VoiceConnection = vc
	p.VoiceChannelID = &channelID
	p.VoiceJoinedAt = &joinedAt
	p.VoiceChannelMutex.Unlock()
	if p.playbackState != nil {
		p.playbackState.ClearCurrent()
		p.playbackState.ClearNext()
	}
	p.currentItemMutex.Lock()
	p.CurrentItem = nil
	p.currentItemMutex.Unlock()
	p.activePlaybackData = nil
	if p.Queue != nil {
		p.Queue.Mutex.Lock()
		for _, item := range p.Queue.Items {
			if item != nil && item.LoadResult != nil && item.LoadResult.PlaybackEpoch != p.playbackEpoch.Load() {
				item.LoadResult = nil
			}
		}
		p.Queue.Mutex.Unlock()
	}
	p.playbackRecovering.Store(false)
	p.configureVoiceRecoveryLocked(3)
	return QueueAdmissionToken{owner: p, guildID: p.GuildID, userID: userID, channelID: channelID, requestedChannelID: channelID, generation: generation, playbackEpoch: p.playbackEpoch.Load(), connection: vc}, true
}

func (p *GuildPlayer) resetVoiceRecoveryAttempts() {
	p.voiceLifecycleMu.Lock()
	p.reconnectAttempts = 0
	p.voiceLifecycleMu.Unlock()
}

func (p *GuildPlayer) configureVoiceRecovery(maxAttempts int) {
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	p.configureVoiceRecoveryLocked(maxAttempts)
}

func (p *GuildPlayer) configureVoiceRecoveryLocked(maxAttempts int) {
	if p.voiceRecoveryCancel != nil {
		p.voiceRecoveryCancel()
	}
	p.voiceRecoveryCtx, p.voiceRecoveryCancel = context.WithCancel(context.Background())
	p.voiceRecoveryEnabled = true
	p.voiceRecoveryActive = false
	p.voiceRecoveryJoining = nil
	p.maxReconnectAttempts = maxAttempts
	p.reconnectAttempts = 0
}

func (p *GuildPlayer) ownsVoiceRecoveryLocked(ctx context.Context) bool {
	return ctx != nil && !p.resetInProgress && p.voiceRecoveryEnabled && p.voiceRecoveryActive && ctx == p.voiceRecoveryCtx && ctx.Err() == nil
}

func (p *GuildPlayer) runVoiceRecovery(ctx context.Context) {
	if ctx == nil {
		return
	}
	operation, acquired := p.acquireVoiceOperation(ctx, false)
	if !acquired {
		return
	}
	defer p.releaseVoiceOperation(operation)

	p.voiceLifecycleMu.Lock()
	if !p.ownsVoiceRecoveryLocked(ctx) {
		p.voiceLifecycleMu.Unlock()
		return
	}
	attempt := p.reconnectAttempts
	maxAttempts := p.maxReconnectAttempts
	p.voiceLifecycleMu.Unlock()
	log.Infof("Voice reconnection attempt %d/%d for guild %s", attempt, maxAttempts, p.GuildID)
	guildNumber, _ := strconv.ParseUint(p.GuildID, 10, 64)
	diagnostics.RecordAsync(diagnostics.RecoveryAttempt, attempt, guildNumber)

	// This hook gives lifecycle tests a deterministic point between admission
	// and the destructive phase. It is nil in production.
	if p.voiceRecoveryBeforeDetach != nil {
		p.voiceRecoveryBeforeDetach()
	}

	savedItem, currentChannelID, staleVC, ok := p.detachVoiceForRecovery(ctx)
	if !ok {
		p.retryVoiceRecoveryOwned(ctx)
		return
	}
	p.disconnectVoice(staleVC)
	if p.Player != nil {
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := p.Player.WaitStopped(waitCtx)
		cancel()
		if err != nil {
			log.Warnf("Voice recovery cannot prove old playback settled: %v", err)
			p.handleVoiceRecoveryFailureOwned(ctx)
			return
		}
	}

	// Attempt to rejoin the voice channel
	if currentChannelID != "" {
		// The stale VC disconnect above may block. Recheck ownership only after
		// it returns, immediately before beginning a new Discord join, so Reset,
		// idle cleanup, or a user join can cancel the recovery in that window.
		if !p.beginVoiceRecoveryJoin(ctx) {
			return
		}
		log.Infof("Attempting to rejoin voice channel %s in guild %s", currentChannelID, p.GuildID)

		vc, err := p.joinVoiceForRecovery(currentChannelID)
		p.finishVoiceRecoveryJoin(ctx)
		if err != nil {
			log.Errorf("Failed to rejoin voice channel for guild %s: %v", p.GuildID, err)

			p.retryVoiceRecoveryOwned(ctx)
			return
		}
		if !p.ownsVoiceRecovery(ctx) {
			// A reset or idle cleanup won while the join was in flight. Do not
			// publish the stale connection back onto the player.
			p.disconnectVoice(vc)
			return
		}

		if !p.commitVoiceRecovery(ctx, vc, savedItem) {
			p.disconnectVoice(vc)
			p.handleVoiceRecoveryFailureOwned(ctx)
		} else {
			diagnostics.RecordAsync(diagnostics.RecoverySucceeded, attempt, guildNumber)
		}
		return
	}
	p.finishVoiceRecovery(ctx)
}

// detachVoiceForRecovery claims and detaches the currently published voice
// connection while holding lifecycle ownership. Teardown invalidates that
// ownership before publishing a user-directed connection, so a stale recovery
// can never stop playback or disconnect a later user connection.
func (p *GuildPlayer) detachVoiceForRecovery(ctx context.Context) (*GuildQueueItem, string, *discordgo.VoiceConnection, bool) {
	lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if !p.lockPlaybackEvents(lockCtx) {
		log.Warnf("Voice recovery could not acquire settled controller state for guild %s: %v", p.GuildID, lockCtx.Err())
		return nil, "", nil, false
	}
	defer p.playbackEventsMu.Unlock()
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	if !p.ownsVoiceRecoveryLocked(ctx) {
		return nil, "", nil, false
	}

	p.currentItemMutex.RLock()
	savedItem := p.CurrentItem
	p.currentItemMutex.RUnlock()
	if !p.playbackRecovering.Load() {
		if savedItem != nil && savedItem.ProbedDuration > 0 && p.Player != nil {
			if pos, ok := p.Player.RecoveryPosition(p.playbackEpoch.Load(), p.activePlaybackInvocationID, savedItem.Video.VideoID); ok {
				p.VoiceChannelMutex.RLock()
				buffered := 0
				if p.VoiceConnection != nil {
					buffered = cap(p.VoiceConnection.OpusSend)
				}
				p.VoiceChannelMutex.RUnlock()
				offset := pos - time.Duration(buffered)*20*time.Millisecond - time.Second
				if offset >= 5*time.Second && offset < savedItem.ProbedDuration-3*time.Second {
					savedItem.RecoveryOffset = offset
				}
			}
		}
		p.invalidatePlaybackEpochLocked()
	}

	p.VoiceChannelMutex.Lock()
	channelID := ""
	if p.VoiceChannelID != nil {
		channelID = *p.VoiceChannelID
	}
	staleVC := p.VoiceConnection
	p.VoiceConnection = nil
	p.VoiceChannelMutex.Unlock()

	if p.Player != nil && p.Player.IsPlaying() {
		p.Player.Stop()
		log.Infof("Stopped playback for voice recovery in guild %s", p.GuildID)
	}
	return savedItem, channelID, staleVC, true
}

// commitVoiceRecovery publishes every successful recovery side effect while
// ownership is held. Invalidation either happens before this point (and none
// of these effects occur) or after this recovery has committed as current.
func (p *GuildPlayer) commitVoiceRecovery(ctx context.Context, vc *discordgo.VoiceConnection, savedItem *GuildQueueItem) bool {
	lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if !p.lockPlaybackEvents(lockCtx) {
		return false
	}
	defer p.playbackEventsMu.Unlock()
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	if !p.ownsVoiceRecoveryLocked(ctx) {
		return false
	}

	if p.playbackState != nil {
		p.playbackState.ClearCurrent()
		p.playbackState.ClearNext()
	}
	p.currentItemMutex.Lock()
	p.CurrentItem = nil
	p.currentItemMutex.Unlock()
	p.activePlaybackData = nil
	// Cached buffers belong to old requests; reload successors in this epoch.
	if p.Queue != nil {
		p.Queue.Mutex.Lock()
		for _, item := range p.Queue.Items {
			if item != nil {
				item.LoadResult = nil
			}
		}
		p.Queue.Mutex.Unlock()
	}
	p.playbackRecovering.Store(false)

	p.VoiceChannelMutex.Lock()
	p.VoiceConnection = vc
	p.VoiceChannelMutex.Unlock()

	if savedItem != nil && p.Queue != nil {
		freshItem := &GuildQueueItem{
			RecoveryOffset: savedItem.RecoveryOffset,
			Video:          savedItem.Video,
			ProbedDuration: savedItem.ProbedDuration,
			AddedAt:        time.Now(),
			LoadAttempts:   0,
			MaxAttempts:    3,
			Context:        context.Background(),
			IsRadioPick:    savedItem.IsRadioPick,
			Interaction:    savedItem.Interaction,
			streamReady:    make(chan struct{}),
		}
		p.Queue.Mutex.Lock()
		p.Queue.Items = append([]*GuildQueueItem{freshItem}, p.Queue.Items...)
		p.Queue.Mutex.Unlock()
		log.Infof("Re-queued '%s' for fresh playback after voice recovery", savedItem.Video.Title)
		select {
		case p.Queue.notifications <- QueueEvent{Type: EventAdd, Item: freshItem}:
			log.Debugf("Recovery requeue notified for guild %s: %s", p.GuildID, freshItem.Video.Title)
		default:
			// Do not strand the replay when an unrelated queue event filled
			// the buffer. handleAdd still validates epoch and item ownership.
			go p.handleAdd(QueueEvent{Type: EventAdd, Item: freshItem})
		}
	} else if p.Queue != nil {
		// The old terminal event may have settled before detach, leaving a
		// successor in the queue but no interrupted CurrentItem to requeue.
		go p.playNextForEpoch(p.playbackEpoch.Load())
	}

	p.reconnectAttempts = 0
	if p.GetLastTextChannelID() != "" {
		p.sendVoiceRecoveryMessage("🔄 Voice connection restored. Restarting playback.")
	}
	p.voiceRecoveryActive = false
	log.Infof("Successfully reconnected to voice channel for guild %s", p.GuildID)
	return true
}

func (p *GuildPlayer) ownsVoiceRecovery(ctx context.Context) bool {
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	return p.ownsVoiceRecoveryLocked(ctx)
}

// beginVoiceRecoveryJoin is the final ownership gate before Discord I/O. A
// Discord voice join has no context-aware cancellation API, so invalidation
// racing after this point may let the request finish, but the generation check
// after it guarantees the result is never published and is disconnected.
func (p *GuildPlayer) beginVoiceRecoveryJoin(ctx context.Context) bool {
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	if !p.ownsVoiceRecoveryLocked(ctx) {
		return false
	}
	p.voiceRecoveryJoining = ctx
	return true
}

func (p *GuildPlayer) finishVoiceRecoveryJoin(ctx context.Context) {
	p.voiceLifecycleMu.Lock()
	defer p.voiceLifecycleMu.Unlock()
	if p.voiceRecoveryJoining == ctx {
		p.voiceRecoveryJoining = nil
	}
}

func (p *GuildPlayer) joinVoiceForRecovery(channelID string) (*discordgo.VoiceConnection, error) {
	if p.voiceRecoveryJoin != nil {
		return p.voiceRecoveryJoin(channelID)
	}
	p.prepareVoiceConnectionForJoin()
	return discord.JoinVoiceChannel(p.Discord, p.GuildID, channelID)
}

// handleVoiceRecoveryFailure handles the case when an owned recovery completely
// fails. It first claims the lifecycle state, so a canceled retry cannot tear
// down a newer user-directed connection.
func (p *GuildPlayer) handleVoiceRecoveryFailure(ctx context.Context) {
	operation, acquired := p.acquireVoiceOperation(ctx, false)
	if !acquired {
		return
	}
	defer p.releaseVoiceOperation(operation)
	p.handleVoiceRecoveryFailureOwned(ctx)
}

// handleVoiceRecoveryFailureOwned requires the caller to hold the per-player
// voice I/O operation lease.
func (p *GuildPlayer) handleVoiceRecoveryFailureOwned(ctx context.Context) {
	p.voiceLifecycleMu.Lock()
	if !p.ownsVoiceRecoveryLocked(ctx) {
		p.voiceLifecycleMu.Unlock()
		return
	}
	p.voiceRecoveryActive = false
	p.voiceRecoveryEnabled = false
	p.reconnectAttempts = 0
	p.VoiceChannelMutex.Lock()
	vc := p.VoiceConnection
	p.VoiceConnection = nil
	p.VoiceChannelID = nil
	p.VoiceChannelMutex.Unlock()
	if p.Player != nil {
		p.Player.Stop()
	}
	if p.voiceMonitorStop != nil {
		close(p.voiceMonitorStop)
		p.voiceMonitorStop = nil
	}
	p.stopNowPlayingUpdates()
	p.clearNowPlayingCard() // state snapshot only; HTTP is asynchronous
	p.voiceLifecycleMu.Unlock()

	guildNumber, _ := strconv.ParseUint(p.GuildID, 10, 64)
	diagnostics.RecordAsync(diagnostics.RecoveryFailed, 0, guildNumber)
	log.Errorf("Voice connection recovery failed for guild %s, stopping playback", p.GuildID)
	p.disconnectVoice(vc)

	// Send notification to channel about failure
	if p.GetLastTextChannelID() != "" {
		p.sendVoiceRecoveryMessage("❌ Voice connection lost and recovery failed. Use a play command to reconnect.")
	}

}

// disconnectVoiceConnection removes the published connection under the same
// lock used by playback and monitor readers, then disconnects the detached
// connection. Keeping the network call outside the lock avoids blocking those
// readers while preserving single ownership of the player fields.
func (p *GuildPlayer) disconnectVoiceConnection(clearChannelID bool) {
	p.VoiceChannelMutex.Lock()
	vc := p.VoiceConnection
	p.VoiceConnection = nil
	if clearChannelID {
		p.VoiceChannelID = nil
	}
	p.VoiceChannelMutex.Unlock()

	p.disconnectVoice(vc)
}

func (p *GuildPlayer) disconnectVoice(vc *discordgo.VoiceConnection) {
	if vc == nil {
		return
	}
	var err error
	if p.voiceRecoveryDisconnect != nil {
		err = p.voiceRecoveryDisconnect(vc)
	} else {
		err = vc.Disconnect()
	}
	if err != nil {
		log.Errorf("Error disconnecting from voice for guild %s: %v", p.GuildID, err)
	}
}

func (p *GuildPlayer) sendVoiceRecoveryMessage(message string) {
	if p.voiceRecoveryMessage != nil {
		p.voiceRecoveryMessage(message)
		return
	}
	go p.sendRecoveryMessage(message)
}

// sendRecoveryMessage sends a message to the last active text channel
func (p *GuildPlayer) sendRecoveryMessage(message string) {
	textCh := p.GetLastTextChannelID()
	if p.Discord != nil && textCh != "" {
		_, err := p.Discord.ChannelMessageSend(textCh, message)
		if err != nil {
			log.Errorf("Failed to send recovery message to channel %s: %v", textCh, err)
		}
	}
}

// syncNextFromQueue reads the queue's next item and pushes it into PlaybackState.
// Call after queue mutations that may change the next-queued item.
func (p *GuildPlayer) resolveQueuedBy(item *GuildQueueItem) string {
	if item == nil || item.Interaction == nil || item.Interaction.UserID == "" {
		return ""
	}
	if p.DB != nil {
		return p.DB.GetOrFetchUsername(p.GuildID, item.Interaction.UserID)
	}
	return ""
}

func (p *GuildPlayer) syncNextFromQueue() {
	next := p.GetNext()
	if next != nil {
		currentNext := p.playbackState.Next()
		queuedBy := p.resolveQueuedBy(next)
		if currentNext != nil && currentNext.VideoID == next.Video.VideoID &&
			currentNext.IsRadioPick == next.IsRadioPick &&
			currentNext.QueuedBy == queuedBy {
			return
		}
		p.playbackState.SetNext(&SongInfo{
			Title:       next.Video.Title,
			VideoID:     next.Video.VideoID,
			IsRadioPick: next.IsRadioPick,
			QueuedBy:    queuedBy,
			ChannelName: next.Video.ChannelName,
		})
	} else {
		p.playbackState.ClearNext()
	}
}

// startTTSWatcher starts the serial TTS watcher goroutine. It waits on
// PlaybackState.regenNotify and generates transition TTS one at a time.
// Never more than one generation in flight per guild.
// The stop channel is captured by value in the closure so that Reset can
// close it (notifying the goroutine) and replace p.ttsWatcherStop with a
// fresh channel without the old goroutine racing on the new one.
func (p *GuildPlayer) startTTSWatcher() {
	stop := make(chan struct{})
	p.ttsWatcherStop = stop
	go func() {
		for {
			select {
			case <-p.playbackState.regenNotify:
				p.generateTransitionTTS()
			case <-stop:
				return
			}
		}
	}()
}

// generateTransitionTTS generates a between-songs transition TTS announcement
// based on the current and next songs in PlaybackState. Called serially by
// the TTS watcher goroutine — never call this concurrently.
func (p *GuildPlayer) generateTransitionTTS() {
	if !p.GetAnnounceEnabled() || !config.Config.Gemini.Enabled || tts.Get() == nil {
		return
	}

	current := p.playbackState.Current()
	next := p.playbackState.Next()

	if current == nil || next == nil {
		return
	}

	// Guard against "X → X" if the queue hasn't settled yet.
	if current.VideoID == next.VideoID {
		return
	}

	// Claim a generation slot so newer signals can supersede this one.
	gen := p.playbackState.StartRegen()

	// Build recent history for Gemini context
	recentEntries := p.SongHistory.GetRecent(5)
	recentHistory := make([]string, len(recentEntries))
	for i, entry := range recentEntries {
		recentHistory[i] = entry.Title
	}

	// Use a detached context so Reset/playerCtx cancellation doesn't
	// abort mid-flight TTS generation. The TTS watcher goroutine is
	// stopped separately via ttsWatcherStop.
	ctx := context.Background()
	span := sentry.StartSpan(ctx, "tts.pre_generate")
	defer span.Finish()
	ctx = span.Context()

	scriptCtx, scriptCancel := context.WithTimeout(ctx, 10*time.Second)
	defer scriptCancel()
	// Use Deezer-resolved artist name for the current song when available
	// (it's been playing for a while so resolution likely completed)
	var currentArtist string
	p.currentItemMutex.RLock()
	if p.CurrentItem != nil && p.CurrentItem.DeezerMeta != nil {
		currentArtist = p.CurrentItem.DeezerMeta.ArtistName
	}
	p.currentItemMutex.RUnlock()

	script := gemini.GenerateDJScript(scriptCtx, gemini.DJScriptContext{
		Type:                gemini.AnnouncementTransition,
		CurrentSong:         current.Title,
		CurrentChannelName:  current.ChannelName,
		CurrentArtistName:   currentArtist,
		NextSong:            next.Title,
		NextChannelName:     next.ChannelName,
		RecentHistory:       recentHistory,
		IsRadioPick:         next.IsRadioPick,
		CurrentQueuedBy:     current.QueuedBy,
		NextQueuedBy:        next.QueuedBy,
		VoiceChannelMembers: p.getVoiceChannelMemberNames(),
	})
	if script == "" {
		return
	}

	ttsCtx, ttsCancel := context.WithTimeout(ctx, gemini.TTSTimeout)
	defer ttsCancel()
	audioBytes, err := tts.Get().Synthesize(ttsCtx, script, tts.ResolveVoice(p.GetAnnounceVoice()))
	if err != nil {
		log.Errorf("TTS generation failed: %v", err)
		sentry.CaptureException(err)
		return
	}

	samples, convErr := audio.ConvertTTSToDiscord(audioBytes)
	if convErr != nil {
		log.Errorf("TTS audio conversion failed: %v", convErr)
		sentry.CaptureException(convErr)
		return
	}

	ttsPlayback := &audio.TTSPlayback{Samples: samples}
	if p.playbackState.SetTTSBuffer(gen, ttsPlayback) {
		log.Infof("TTS generated for transition: %s → %s (script=%d chars, audio=%d bytes, pcm=%d samples)",
			current.Title, next.Title, len(script), len(audioBytes), len(samples))
	} else {
		log.Debugf("TTS generation %d superseded, discarding", gen)
	}
}

// playNoMoreSongsMessage generates and plays a "no more songs" announcement
// when the queue runs dry. Runs as a goroutine - errors are logged but silent.
func (p *GuildPlayer) playNoMoreSongsMessage() {
	p.playbackEventsMu.Lock()
	ctx, cancel := p.contextForPlaybackEpoch(p.playerCtx)
	epoch := p.playbackEpoch.Load()
	p.playbackEventsMu.Unlock()
	defer cancel()
	p.playNoMoreSongsMessageWithEpoch(ctx, epoch)
}

func (p *GuildPlayer) playNoMoreSongsMessageWithEpoch(ctx context.Context, epoch uint64) {

	scriptCtx, scriptCancel := context.WithTimeout(ctx, 10*time.Second)
	defer scriptCancel()
	script := gemini.GenerateDJScript(scriptCtx, gemini.DJScriptContext{
		Type:                gemini.AnnouncementQueueEmpty,
		VoiceChannelMembers: p.getVoiceChannelMemberNames(),
	})
	if script == "" {
		script = "That's all for now. Hit up /radio and I'll keep the vibes going based on what we've been playing. Or queue something specific with /play."
	}

	ttsCtx, ttsCancel := context.WithTimeout(ctx, gemini.TTSTimeout)
	defer ttsCancel()
	audioBytes, err := tts.Get().Synthesize(ttsCtx, script, tts.ResolveVoice(p.GetAnnounceVoice()))
	if err != nil {
		log.Errorf("No-more-songs TTS generation failed: %v", err)
		sentry.CaptureException(err)
		return
	}

	samples, convErr := audio.ConvertTTSToDiscord(audioBytes)
	if convErr != nil {
		log.Errorf("No-more-songs audio conversion failed: %v", convErr)
		sentry.CaptureException(convErr)
		return
	}

	tts := &audio.TTSPlayback{Samples: samples}

	p.playbackEventsMu.Lock()
	if p.playbackRecovering.Load() || p.playbackEpoch.Load() != epoch || ctx.Err() != nil {
		p.playbackEventsMu.Unlock()
		return
	}
	p.VoiceChannelMutex.RLock()
	vc := p.VoiceConnection
	p.VoiceChannelMutex.RUnlock()
	p.playbackEventsMu.Unlock()
	if vc == nil {
		return
	}

	if err := p.Player.PlayAnnouncementWithEpoch(ctx, tts, vc, epoch); err != nil {
		log.Errorf("No-more-songs announcement playback failed: %v", err)
		sentry.CaptureException(err)
	}
}

// enrichNowPlayingMetadata layers Deezer enrichment (genre, BPM, album, artist,
// artwork) onto an already-built NowPlayingMetadata when available. DeezerMeta
// resolves in the background (see PlaybackStarted handling), so it's typically
// nil on the initial card and only populated by the time of a later update
// (periodic refresh or the commentary update).
func (p *GuildPlayer) enrichNowPlayingMetadata(metadata *discord.NowPlayingMetadata, queueItem *GuildQueueItem) {
	p.currentItemMutex.RLock()
	dm := queueItem.DeezerMeta
	p.currentItemMutex.RUnlock()

	if dm == nil {
		return
	}

	metadata.BPM = dm.BPM
	metadata.Album = dm.AlbumName
	metadata.AlbumYear = dm.AlbumYear
	if dm.AlbumYear != "" {
		metadata.Album = dm.AlbumName + " (" + dm.AlbumYear + ")"
	}
	metadata.Popularity = dm.Popularity
	if dm.AlbumArtURL != "" {
		metadata.ThumbnailURL = dm.AlbumArtURL
	}
	if dm.ArtistName != "" {
		metadata.Artist = dm.ArtistName
	}
}

// sendNowPlayingCard creates and sends a now-playing embed
func (p *GuildPlayer) sendNowPlayingCard(queueItem *GuildQueueItem) {
	p.sendNowPlayingCardWithEpoch(queueItem, p.playbackEpoch.Load())
}

func (p *GuildPlayer) sendNowPlayingCardWithEpoch(queueItem *GuildQueueItem, epoch uint64) {
	textCh := p.GetLastTextChannelID()
	if textCh == "" {
		log.Debug("No text channel to send now-playing card")
		return
	}

	p.playbackEventsMu.Lock()
	if !p.currentItemInEpoch(queueItem, epoch) {
		p.playbackEventsMu.Unlock()
		return
	}

	// Get duration preferring probed > load result > YouTube metadata
	var duration time.Duration
	if queueItem.ProbedDuration > 0 {
		duration = queueItem.ProbedDuration
	} else if queueItem.LoadResult != nil && queueItem.LoadResult.Duration > 0 {
		duration = queueItem.LoadResult.Duration
	} else if queueItem.Video.Duration > 0 {
		duration = queueItem.Video.Duration
	}

	// Build metadata
	metadata := &discord.NowPlayingMetadata{
		VideoID:         queueItem.Video.VideoID,
		Title:           queueItem.Video.Title,
		Duration:        duration,
		CurrentPosition: 0,
		IsPlaying:       true,
		Volume:          p.Player.GetVolume(),
		GuildID:         p.GuildID,
		Commentary:      "", // Will be populated async by Gemini
	}
	p.enrichNowPlayingMetadata(metadata, queueItem)

	// Build embed (no buttons - use commands instead)
	embed := discord.BuildNowPlayingEmbed(metadata)

	// Include a discoverable hint about /announce occasionally when DJ announcements are on
	content := ""
	if p.GetAnnounceEnabled() && rand.Float32() < 0.15 {
		content = "-# 💡 Use /announce to disable DJ voice announcements"
	}

	p.playbackEventsMu.Unlock()

	// Send message without holding controller or card state locks.
	var message *discordgo.Message
	var err error
	if p.nowPlayingSend != nil {
		message, err = p.nowPlayingSend(textCh, content, embed)
	} else {
		message, err = discord.SendChannelMessage(textCh, content, embed, nil)
	}
	if err != nil {
		log.Errorf("Failed to send now-playing card: %v", err)
		if discord.IsMissingPermissions(err) {
			if p.permFallbackSent.CompareAndSwap(false, true) {
				discord.SendPermissionErrorFallback(textCh)
			}
		} else {
			sentry.CaptureException(err)
		}
		return
	}

	// A completed old HTTP request must not publish over a replay's card.
	p.playbackEventsMu.Lock()
	defer p.playbackEventsMu.Unlock()
	if !p.currentItemInEpoch(queueItem, epoch) {
		return
	}
	p.nowPlayingMutex.Lock()
	// Store message ID and current item for updates
	p.NowPlayingMessageID = &message.ID
	p.NowPlayingChannelID = &textCh
	p.nowPlayingCurrentItem = queueItem
	p.nowPlayingMutex.Unlock()

	log.Debugf("Sent now-playing card: %s", message.ID)

	// Start periodic updates
	p.startNowPlayingUpdates(queueItem)

	// Fire off async Gemini commentary generation
	go p.generateAndUpdateCommentary(queueItem)
}

// generateAndUpdateCommentary generates AI commentary for the current song and updates the now-playing card
func (p *GuildPlayer) generateAndUpdateCommentary(queueItem *GuildQueueItem) {
	// Commentary is optional. A detached UI task must not panic before
	// configuration is initialized (or do work while Gemini is disabled).
	if config.Config == nil || !config.Config.Gemini.Enabled {
		return
	}
	// Get recent song history for context
	recentEntries := p.SongHistory.GetRecent(10)
	recentSongs := make([]string, len(recentEntries))
	for i, entry := range recentEntries {
		recentSongs[i] = entry.Title
	}

	// Build Deezer-derived context for Gemini when metadata has resolved by now.
	var songCtx *gemini.SongContext
	p.currentItemMutex.RLock()
	dm := queueItem.DeezerMeta
	p.currentItemMutex.RUnlock()
	if dm != nil {
		songCtx = &gemini.SongContext{
			ArtistName: dm.ArtistName,
			BPM:        dm.BPM,
			AlbumName:  dm.AlbumName,
			AlbumYear:  dm.AlbumYear,
			Popularity: dm.Popularity,
		}
		if genre := p.GetRadioGenre(); genre != "" {
			songCtx.RadioMode = "genre:" + genre
		} else if artist := p.GetRadioArtistName(); artist != "" {
			songCtx.RadioMode = "artist:" + artist
		} else if theme := p.GetRadioTheme(); theme != "" {
			songCtx.RadioMode = "vibe:" + theme
		}
	}

	// Generate commentary using Gemini
	ctx := context.Background()
	commentary := gemini.GenerateNowPlayingCommentary(ctx, queueItem.Video.Title, queueItem.Video.ChannelName, recentSongs, queueItem.IsRadioPick, songCtx)

	if commentary == "" {
		log.Debug("No commentary generated by Gemini, skipping update")
		return
	}

	// Update the now-playing card with the new commentary
	p.nowPlayingMutex.Lock()

	// Only update if this is still the current song
	if p.nowPlayingCurrentItem != queueItem {
		p.nowPlayingMutex.Unlock()
		log.Debug("Song changed before commentary was ready, skipping update")
		return
	}

	if p.NowPlayingMessageID == nil || p.NowPlayingChannelID == nil {
		p.nowPlayingMutex.Unlock()
		return
	}
	queueItem.Commentary = commentary

	// Get current position and duration
	currentPosition := p.Player.GetPosition()
	var duration time.Duration
	if queueItem.ProbedDuration > 0 {
		duration = queueItem.ProbedDuration
	} else if queueItem.LoadResult != nil && queueItem.LoadResult.Duration > 0 {
		duration = queueItem.LoadResult.Duration
	} else if queueItem.Video.Duration > 0 {
		duration = queueItem.Video.Duration
	}

	// Build updated metadata with commentary
	metadata := &discord.NowPlayingMetadata{
		VideoID:         queueItem.Video.VideoID,
		Title:           queueItem.Video.Title,
		Duration:        duration,
		CurrentPosition: currentPosition,
		IsPlaying:       p.Player.IsPlaying(),
		Volume:          p.Player.GetVolume(),
		GuildID:         p.GuildID,
		Commentary:      commentary,
	}
	p.enrichNowPlayingMetadata(metadata, queueItem)

	// Build embed (no buttons - use commands instead)
	embed := discord.BuildNowPlayingEmbed(metadata)

	// Update message
	channelID, messageID := *p.NowPlayingChannelID, *p.NowPlayingMessageID
	p.nowPlayingMutex.Unlock()
	if err := discord.EditChannelMessage(channelID, messageID, "", embed, nil); err != nil {
		log.Warnf("Failed to update now-playing card with commentary: %v", err)
	} else {
		log.Debugf("Updated now-playing card with Gemini commentary")
	}
}

// updateNowPlayingCard updates progress bar and metadata
func (p *GuildPlayer) updateNowPlayingCard(queueItem *GuildQueueItem) error {
	p.nowPlayingMutex.Lock()

	if p.NowPlayingMessageID == nil || p.NowPlayingChannelID == nil {
		p.nowPlayingMutex.Unlock()
		return nil
	}

	// Guard against stale ticker goroutines writing to the wrong song's card.
	// The goroutine may have been blocked on the mutex during a song transition;
	// by the time it unblocks, nowPlayingCurrentItem has already changed.
	if p.nowPlayingCurrentItem != queueItem {
		p.nowPlayingMutex.Unlock()
		return nil
	}

	// Get current position from player
	currentPosition := p.Player.GetPosition()

	// Get duration preferring probed > load result > YouTube metadata
	var duration time.Duration
	if queueItem.ProbedDuration > 0 {
		duration = queueItem.ProbedDuration
	} else if queueItem.LoadResult != nil && queueItem.LoadResult.Duration > 0 {
		duration = queueItem.LoadResult.Duration
	} else if queueItem.Video.Duration > 0 {
		duration = queueItem.Video.Duration
	}

	// Build updated metadata
	metadata := &discord.NowPlayingMetadata{
		VideoID:         queueItem.Video.VideoID,
		Title:           queueItem.Video.Title,
		Duration:        duration,
		CurrentPosition: currentPosition,
		IsPlaying:       p.Player.IsPlaying(),
		Volume:          p.Player.GetVolume(),
		GuildID:         p.GuildID,
		Commentary:      queueItem.Commentary, // Preserve any generated commentary
	}
	p.enrichNowPlayingMetadata(metadata, queueItem)

	// Build embed (no buttons - use commands instead)
	embed := discord.BuildNowPlayingEmbed(metadata)

	// Update message
	channelID, messageID := *p.NowPlayingChannelID, *p.NowPlayingMessageID
	p.nowPlayingMutex.Unlock()
	return discord.EditChannelMessage(channelID, messageID, "", embed, nil)
}

// startNowPlayingUpdates starts periodic progress updates
func (p *GuildPlayer) startNowPlayingUpdates(queueItem *GuildQueueItem) {
	// Stop any existing updater
	p.nowPlayingUpdatesMu.Lock()
	if p.nowPlayingUpdateStop != nil {
		close(p.nowPlayingUpdateStop)
	}
	stop := make(chan struct{})
	p.nowPlayingUpdateStop = stop
	p.nowPlayingUpdatesMu.Unlock()

	go func() {
		ticker := time.NewTicker(2 * time.Second) // Update every 2 seconds
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				if err := p.updateNowPlayingCard(queueItem); err != nil {
					log.Warnf("Failed to update now-playing card: %v", err)
					if discord.IsMissingPermissions(err) {
						log.Warn("Stopping now-playing updates due to missing permissions")
						return
					}
				}
			case <-stop:
				log.Debug("Stopping now-playing updates")
				return
			}
		}
	}()
}

// stopNowPlayingUpdates stops periodic updates
func (p *GuildPlayer) stopNowPlayingUpdates() {
	p.nowPlayingUpdatesMu.Lock()
	defer p.nowPlayingUpdatesMu.Unlock()
	if p.nowPlayingUpdateStop != nil {
		close(p.nowPlayingUpdateStop)
		p.nowPlayingUpdateStop = nil
	}
}

// clearNowPlayingCard clears the now-playing card state and updates Discord to show completion
func (p *GuildPlayer) clearNowPlayingCard() {
	p.nowPlayingMutex.Lock()
	defer p.nowPlayingMutex.Unlock()

	// If we have an active message, update it to show completion
	if p.NowPlayingMessageID != nil && p.NowPlayingChannelID != nil && p.nowPlayingCurrentItem != nil {
		duration := p.nowPlayingCurrentItem.Video.Duration
		if duration == 0 && p.nowPlayingCurrentItem.ProbedDuration > 0 {
			duration = p.nowPlayingCurrentItem.ProbedDuration
		}

		metadata := &discord.NowPlayingMetadata{
			VideoID:         p.nowPlayingCurrentItem.Video.VideoID,
			Title:           p.nowPlayingCurrentItem.Video.Title,
			Duration:        duration,
			CurrentPosition: duration, // 100% complete
			IsPlaying:       false,
			Volume:          p.Player.GetVolume(),
			GuildID:         p.GuildID,
			Commentary:      "✅ Completed",
		}

		embed := discord.BuildNowPlayingEmbed(metadata)
		channelID, messageID := *p.NowPlayingChannelID, *p.NowPlayingMessageID
		go func() {
			if err := discord.EditChannelMessage(channelID, messageID, "", embed, nil); err != nil {
				log.Warnf("Failed to update now-playing card on completion: %v", err)
			}
		}()
	}

	p.NowPlayingMessageID = nil
	p.NowPlayingChannelID = nil
	p.nowPlayingCurrentItem = nil
}
