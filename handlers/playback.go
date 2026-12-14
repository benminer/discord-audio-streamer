package handlers

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	sentry "github.com/getsentry/sentry-go"
	log "github.com/sirupsen/logrus"

	"beatbot/audio"
	"beatbot/config"
	"beatbot/controller"
	"beatbot/database"
	"beatbot/deezer"
	"beatbot/discord"
	"beatbot/gemini"
	"beatbot/helpers"
	"beatbot/sentryhelper"
	"beatbot/tts"
	"beatbot/youtube"

	"github.com/bwmarrin/discordgo"
	"gopkg.in/hraban/opus.v2"
)

// volumeLocks serializes per-guild volume changes so a concurrent durable write
// and live apply cannot leave the stored and live values out of sync.
var volumeLocks sync.Map // guildID -> *sync.Mutex

func guildVolumeLock(guildID string) *sync.Mutex {
	lock, _ := volumeLocks.LoadOrStore(guildID, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

// handleVolume runs asynchronously (deferred interaction): a durable write can
// block on SQLite contention past Discord's 3s response window, so the work
// happens in the deferred worker and replies are sent as follow-ups. Per guild it
// serializes resolve-player -> durable write -> live apply so the stored and live
// volumes cannot diverge.
func (manager *Manager) handleVolume(ctx context.Context, transaction *sentry.Span, interaction *Interaction) {
	defer func() {
		if err := recover(); err != nil {
			sentryhelper.CaptureException(ctx, fmt.Errorf("panic in handleVolume: %v", err))
			transaction.Status = sentry.SpanStatusInternalError
		}
		transaction.Finish()
	}()

	volume, err := strconv.Atoi(interaction.Data.Options[0].Value)
	if err != nil {
		// Preserve the existing invalid-input reply.
		// Public: the deferred /volume ack is public, so follow-ups are public.
		manager.SendError(interaction, "Invalid volume", false)
		return
	}
	// Preserve the existing 0..150 range behavior (audio.SetVolume clamps);
	// persist the clamped value so a reload matches what was applied.
	volume = normalizeVolume(volume)

	db := manager.getDB()
	if db == nil {
		manager.SendError(interaction, "Database is not available; the volume setting can't be saved.", false)
		return
	}

	// Resolve, persist, and apply under a per-guild lock so concurrent /volume
	// commands cannot split the stored and live values. The lock is released
	// before reply generation/delivery so a slow webhook cannot stall another
	// same-guild change.
	var (
		player    *controller.GuildPlayer
		playerNil bool
		saveErr   error
	)
	func() {
		lock := guildVolumeLock(interaction.GuildID)
		lock.Lock()
		defer lock.Unlock()

		player = manager.getPlayer(interaction.GuildID)
		if player == nil {
			playerNil = true
			return
		}
		saveErr = manager.writeGuildVolumeFor(db, interaction.GuildID, volume)
		if saveErr == nil {
			player.Player.SetVolume(volume)
		}
	}()

	if playerNil {
		log.Errorf("player initialization failed for guild %s", interaction.GuildID)
		sentryhelper.CaptureException(ctx, fmt.Errorf("GetPlayer returned nil for guild %s", interaction.GuildID))
		manager.SendError(interaction, "Couldn't prepare the player right now. Please try again.", false)
		return
	}
	if saveErr != nil {
		log.Errorf("Error saving guild volume: %v", saveErr)
		sentryhelper.CaptureException(ctx, saveErr)
		manager.SendError(interaction, "Couldn't save the volume setting. Try again.", false)
		return
	}

	// Track the last text channel in the worker: the shared dispatch skips that
	// for /volume to keep the acknowledgement ahead of any player/DB work.
	if interaction.ChannelID != "" {
		player.SetLastTextChannelID(interaction.ChannelID)
	}

	// Generate the DJ reply with a tight deadline (follow-up, so the 3s
	// interaction window is already satisfied by the deferred acknowledgement).
	djCtx, djCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer djCancel()
	djResponse := helpers.GenerateDJResponse(djCtx, "volume", volume)
	hint := manager.Hints.ShowIfApplicable(interaction.GuildID)
	manager.SendFollowup(ctx, interaction, "", djResponse+hint, false)
}

// writeGuildVolumeFor persists a guild's volume, using the writeGuildVolume test
// seam when set and setGuildVolume otherwise.
func (manager *Manager) writeGuildVolumeFor(db *database.Database, guildID string, volume int) error {
	if manager.writeGuildVolume != nil {
		return manager.writeGuildVolume(db, guildID, volume)
	}
	return setGuildVolume(db, guildID, volume)
}

// normalizeVolume clamps a volume to the supported 0..150 range, matching
// audio.Player.SetVolume, so the applied and persisted values agree.
func normalizeVolume(volume int) int {
	if volume < 0 {
		return 0
	}
	if volume > 150 {
		return 150
	}
	return volume
}

// setGuildVolume persists a guild's volume (including zero) under the existing
// key/value guild_settings table. It is synchronous so the caller can report a
// persistence failure instead of claiming success.
func setGuildVolume(db *database.Database, guildID string, volume int) error {
	return db.SetGuildSetting(guildID, "volume", strconv.Itoa(volume))
}

// todo: need to assure the user is in the voice channel
func (manager *Manager) handlePause(ctx context.Context, interaction *Interaction) Response {
	userName := interaction.Member.User.Username
	player := manager.Controller.GetPlayer(interaction.GuildID)

	if !player.Player.IsPlaying() {
		hint := manager.Hints.ShowIfApplicable(interaction.GuildID)
		return Response{
			Type: 4,
			Data: ResponseData{
				Content: "nothing is playing" + hint,
			},
		}
	}

	if !player.Player.Pause(ctx) {
		hint := manager.Hints.ShowIfApplicable(interaction.GuildID)
		return Response{
			Type: 4,
			Data: ResponseData{
				Content: "Can't pause right now. Try again once a song is playing." + hint,
			},
		}
	}
	// Generate the same friendly DJ reply as before, with a tight deadline so
	// the Discord interaction response remains within its acknowledgement window.
	djCtx, djCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer djCancel()
	djResponse := helpers.GenerateDJResponse(djCtx, "pause")
	hint := manager.Hints.ShowIfApplicable(interaction.GuildID)

	return Response{
		Type: 4,
		Data: ResponseData{
			Content: "@" + userName + " paused - " + djResponse + hint,
		},
	}
}

func (manager *Manager) handleResume(ctx context.Context, interaction *Interaction) Response {
	userName := interaction.Member.User.Username
	player := manager.Controller.GetPlayer(interaction.GuildID)
	player.MarkActivity()

	if !player.Player.IsPlaying() {
		hint := manager.Hints.ShowIfApplicable(interaction.GuildID)
		return Response{
			Type: 4,
			Data: ResponseData{
				Content: "nothing is playing" + hint,
			},
		}
	}

	if !player.Player.Resume(ctx) {
		hint := manager.Hints.ShowIfApplicable(interaction.GuildID)
		return Response{
			Type: 4,
			Data: ResponseData{
				Content: "Can't resume right now. Try again once a song is playing." + hint,
			},
		}
	}
	djCtx, djCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer djCancel()
	djResponse := helpers.GenerateDJResponse(djCtx, "resume")
	hint := manager.Hints.ShowIfApplicable(interaction.GuildID)

	return Response{
		Type: 4,
		Data: ResponseData{
			Content: "@" + userName + " - " + djResponse + hint,
		},
	}
}

func (manager *Manager) handleLoop(ctx context.Context, interaction *Interaction) Response {
	player := manager.Controller.GetPlayer(interaction.GuildID)

	newState := player.ToggleLoop()

	// Generate DJ response with a tight deadline so we never blow Discord's 3s interaction limit
	djCtx, djCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer djCancel()
	djResponse := helpers.GenerateDJResponse(djCtx, "loop", newState)
	hint := manager.Hints.ShowIfApplicable(interaction.GuildID)

	var emoji, status string
	if newState {
		emoji = "🔂"
		status = "**enabled**"
	} else {
		emoji = "➡️"
		status = "**disabled**"
	}

	msg := fmt.Sprintf("%s Loop mode %s — %s", emoji, status, djResponse)
	if song := player.GetCurrentSong(); song != nil && newState {
		msg += fmt.Sprintf(" (current: **%s**)", *song)
	}

	return Response{
		Type: 4,
		Data: ResponseData{
			Content: msg + hint,
			Flags:   64,
		},
	}
}

func (manager *Manager) handleRadio(ctx context.Context, interaction *Interaction) Response {
	player := manager.Controller.GetPlayer(interaction.GuildID)

	var vibe, genre, artistOpt string
	for _, opt := range interaction.Data.Options {
		switch opt.Name {
		case "vibe":
			vibe = strings.TrimSpace(opt.Value)
		case "genre":
			genre = strings.TrimSpace(opt.Value)
		case "artist":
			artistOpt = strings.TrimSpace(opt.Value)
		}
	}
	modeRequested := vibe != "" || genre != "" || artistOpt != ""

	wasEnabled := player.IsRadioEnabled()

	var enabled bool
	if modeRequested {
		enabled = true
		if !wasEnabled {
			player.ToggleRadio()
		}
	} else if wasEnabled {
		enabled = player.ToggleRadio()
		player.ClearRadioMode()
	} else {
		enabled = player.ToggleRadio()
	}

	if enabled {
		voiceState, _ := discord.GetMemberVoiceState(&interaction.Member.User.ID, &interaction.GuildID)
		if voiceState == nil {
			if !wasEnabled {
				player.ToggleRadio()
			}
			return Response{
				Type: 4,
				Data: ResponseData{
					Content: "📻 Join a voice channel first, then try again.",
				},
			}
		}
		if player.ShouldJoinVoice(voiceState.ChannelID) {
			if err := player.JoinVoiceChannel(interaction.Member.User.ID); err != nil {
				if !wasEnabled {
					player.ToggleRadio()
				}
				return Response{
					Type: 4,
					Data: ResponseData{
						Content: "📻 Couldn't join your voice channel: " + err.Error(),
					},
				}
			}
		}

		// Voice checks passed, now it's safe to commit the requested radio mode.
		if genre != "" {
			player.SetRadioGenre(genre)
		} else if artistOpt != "" {
			var artist *deezer.Artist
			if config.Config.Deezer.Enabled {
				resolveCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				artist, _ = deezer.SearchArtist(resolveCtx, artistOpt)
				cancel()
			}
			if artist != nil {
				player.SetRadioArtist(artist.Name, artist.ID)
			} else {
				// Deezer disabled or artist not found: fall back to themed mode
				// so the request still guides picks via Gemini.
				player.SetRadioTheme(artistOpt)
			}
		} else if vibe != "" {
			player.SetRadioTheme(vibe)
		}
	}

	// Generate DJ response with a tight deadline so we never blow Discord's 3s interaction limit
	djCtx, djCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer djCancel()
	djResponse := helpers.GenerateDJResponse(djCtx, "radio", enabled)
	hint := manager.Hints.ShowIfApplicable(interaction.GuildID)

	var msg string
	if enabled {
		theme := player.GetRadioTheme()
		switch {
		case genre != "":
			msg = fmt.Sprintf("📻 Radio mode **enabled** — genre: *%s* — %s", genre, djResponse)
		case artistOpt != "":
			msg = fmt.Sprintf("📻 Radio mode **enabled** — artist: *%s* — %s", artistOpt, djResponse)
		case theme != "":
			msg = fmt.Sprintf("📻 Radio mode **enabled** — vibing to *%s* — %s", theme, djResponse)
		default:
			msg = "📻 Radio mode **enabled** — " + djResponse
		}
		if player.SongHistory.Len() == 0 && !modeRequested {
			msg += "\n*Queue a few songs first so I have something to go off of.*"
		}
	} else {
		msg = "📻 Radio mode **disabled** — " + djResponse
	}

	return Response{
		Type: 4,
		Data: ResponseData{
			Content: msg + hint,
		},
	}
}

func (manager *Manager) handleRequest(ctx context.Context, transaction *sentry.Span, interaction *Interaction) {
	defer func() {
		if err := recover(); err != nil {
			sentryhelper.CaptureException(ctx, fmt.Errorf("panic in handleRequest: %v", err))
			transaction.Status = sentry.SpanStatusInternalError
		}
		transaction.Finish()
	}()

	var suggestion string
	for _, opt := range interaction.Data.Options {
		if opt.Name == "suggestion" {
			suggestion = strings.TrimSpace(opt.Value)
			break
		}
	}
	if suggestion == "" {
		manager.SendFollowup(ctx, interaction, "", "Tell me what you want to hear! 🎵", true)
		return
	}

	voiceState, err := discord.GetMemberVoiceState(&interaction.Member.User.ID, &interaction.GuildID)
	if err != nil {
		log.Errorf("Error getting voice state: %v", err)
		sentryhelper.CaptureException(ctx, err)
		manager.SendError(interaction, "Error getting voice state: "+err.Error(), true)
		return
	}
	if voiceState == nil {
		manager.SendFollowup(ctx, interaction, "", "Join a voice channel first! 🎤", true)
		return
	}

	player := manager.Controller.GetPlayer(interaction.GuildID)
	if player.ShouldJoinVoice(voiceState.ChannelID) {
		if err := player.JoinVoiceChannel(interaction.Member.User.ID); err != nil {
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

	// Get recent history for context
	recentEntries := player.SongHistory.GetRecent(5)
	recentSongs := make([]string, len(recentEntries))
	for i, e := range recentEntries {
		recentSongs[i] = e.Title
	}

	// Generate search queries via Gemini
	queries := gemini.GenerateRequestQueries(ctx, suggestion, recentSongs)
	if len(queries) == 0 {
		manager.SendFollowup(ctx, interaction, "", "Couldn't come up with anything for that. Try a different suggestion? 🤔", true)
		return
	}

	// Search YouTube and collect results BEFORE clearing the queue,
	// so the user doesn't end up with an empty queue if all searches fail.
	type pickedVideo struct {
		video youtube.VideoResponse
	}
	var picks []pickedVideo
	historyIDs := player.SongHistory.GetAllVideoIDs()

	// Merge never-play blocked videos so they are excluded from request picks.
	if db := manager.Controller.GetDB(); db != nil {
		if blocked, err := db.GetBlockedVideoIDs(interaction.GuildID); err == nil {
			for id := range blocked {
				historyIDs[id] = true
			}
		}
	}
	for _, query := range queries {
		videos := youtube.Query(ctx, query)
		if len(videos) == 0 {
			continue
		}
		for _, v := range videos {
			if !historyIDs[v.VideoID] {
				picks = append(picks, pickedVideo{video: v})
				historyIDs[v.VideoID] = true
				break
			}
		}
	}

	if len(picks) == 0 {
		manager.SendFollowup(ctx, interaction, "", "Found nothing good for that. Try something else? 🎵", true)
		return
	}

	// Now that we have confirmed results, clear the queue and add them.
	player.Clear()
	var queued []string
	for _, p := range picks {
		player.Add(ctx, p.video, interaction.Member.User.ID, interaction.Token, manager.AppID, nil)
		queued = append(queued, p.video.Title)
	}

	// Set radio theme and enable radio so it keeps steering picks after the queue drains
	player.SetRadioTheme(suggestion)
	if !player.IsRadioEnabled() {
		player.ToggleRadio()
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("🎧 **DJ Request:** *%s*\n\n", suggestion))
	for i, title := range queued {
		sb.WriteString(fmt.Sprintf("%d. **%s**\n", i+1, title))
	}
	sb.WriteString("\n📻 Radio mode set to this vibe — I'll keep it going.")

	manager.SendFollowup(ctx, interaction, "", sb.String(), false)
}

func (manager *Manager) handleAnnounce(ctx context.Context, interaction *Interaction) Response {
	guildID := interaction.GuildID
	player := manager.Controller.GetPlayer(guildID)

	// Check if "voice" option was provided
	var voiceOption string
	for _, opt := range interaction.Data.Options {
		if opt.Name == "voice" {
			voiceOption = opt.Value
			break
		}
	}

	if voiceOption != "" {
		matchedVoice, valid := tts.ValidateVoice(voiceOption)
		if !valid {
			provider := tts.Get()
			var voiceList string
			if provider != nil {
				voiceList = strings.Join(provider.Voices(), ", ")
			}
			return Response{
				Type: 4,
				Data: ResponseData{
					Content: fmt.Sprintf("Unknown voice **%s**. Available voices: %s", voiceOption, voiceList),
					Flags:   64,
				},
			}
		}

		// Save to DB and update in-memory state
		if player.DB != nil {
			if err := player.DB.SetGuildSetting(guildID, "announce_voice", matchedVoice); err != nil {
				log.Errorf("Failed to save announce voice: %v", err)
			}
		}
		player.SetAnnounceVoice(matchedVoice)

		// Setting a voice implicitly re-enables announcements when they were off.
		wasDisabled := !player.GetAnnounceEnabled()
		if wasDisabled {
			player.SetAnnounceEnabled(true)
			if player.DB != nil {
				if err := player.DB.SetGuildSetting(guildID, "announce_enabled", "true"); err != nil {
					log.Errorf("Failed to save announce setting: %v", err)
				}
			}
			player.TriggerTTSRegen()
		}

		hint := manager.Hints.ShowIfApplicable(guildID)
		msg := fmt.Sprintf("🎙️ DJ voice set to **%s**", matchedVoice)
		if wasDisabled {
			msg += " — announcements enabled"
		}

		return Response{
			Type: 4,
			Data: ResponseData{
				Content: msg + hint,
			},
		}
	}

	// Toggle announce enabled
	player.SetAnnounceEnabled(!player.GetAnnounceEnabled())

	enabledStr := "false"
	if player.AnnounceEnabled {
		enabledStr = "true"
	}

	if player.DB != nil {
		if err := player.DB.SetGuildSetting(guildID, "announce_enabled", enabledStr); err != nil {
			log.Errorf("Failed to save announce setting: %v", err)
		}
	}

	// Generate DJ response with a tight deadline so we never blow Discord's 3s interaction limit
	djCtx, djCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer djCancel()
	djResponse := helpers.GenerateDJResponse(djCtx, "announce", player.GetAnnounceEnabled())
	hint := manager.Hints.ShowIfApplicable(guildID)

	var msg string
	if player.AnnounceEnabled {
		msg = "🎙️ Voice announcements **enabled** — " + djResponse
	} else {
		msg = "🔇 Voice announcements **disabled** — " + djResponse
	}

	return Response{
		Type: 4,
		Data: ResponseData{
			Content: msg + hint,
		},
	}
}

func (manager *Manager) handleVoiceDemo(ctx context.Context, transaction *sentry.Span, interaction *Interaction) {
	defer func() {
		if err := recover(); err != nil {
			sentryhelper.CaptureException(ctx, fmt.Errorf("panic in handleVoiceDemo: %v", err))
			transaction.Status = sentry.SpanStatusInternalError
		}
		transaction.Finish()
	}()

	guildID := interaction.GuildID

	// Check if user is in a voice channel
	voiceState, err := discord.GetMemberVoiceState(&interaction.Member.User.ID, &interaction.GuildID)
	if err != nil {
		log.Errorf("Error getting voice state: %v", err)
		sentryhelper.CaptureException(ctx, err)
		manager.SendError(interaction, "Error getting voice state: "+err.Error(), true)
		return
	}
	if voiceState == nil {
		manager.SendRequest(interaction, "Join a voice channel first!", true)
		return
	}

	player := manager.Controller.GetPlayer(guildID)

	// Join voice if needed
	if player.ShouldJoinVoice(voiceState.ChannelID) {
		if err := player.JoinVoiceChannel(interaction.Member.User.ID); err != nil {
			sentryhelper.CaptureException(ctx, err)
			manager.SendError(interaction, "Error joining voice channel: "+err.Error(), true)
			return
		}
	}

	// Get voice from option, or from guild settings, or default to "Kore"
	var voice string
	for _, opt := range interaction.Data.Options {
		if opt.Name == "voice" {
			voice = opt.Value
			break
		}
	}
	if voice == "" {
		voice = player.GetAnnounceVoice()
	}
	if voice == "" && player.DB != nil {
		if v, _ := player.DB.GetGuildSetting(guildID, "announce_voice"); v != "" {
			voice = v
		}
	}
	if voice == "" {
		if provider := tts.Get(); provider != nil {
			voice = provider.DefaultVoice()
		} else {
			voice = "Aoede"
		}
	}

	// Generate a short demo script via Gemini
	script := gemini.GenerateRawWithoutTone(ctx, "Say something cool and brief as a radio DJ in one sentence. No markdown.")
	if script == "" {
		script = "Testing, testing. Your DJ is live and ready to drop some beats."
	}

	// Generate TTS audio
	provider := tts.Get()
	if provider == nil {
		manager.SendError(interaction, "TTS provider not configured", true)
		return
	}
	audioBytes, err := provider.Synthesize(ctx, script, tts.ResolveVoice(voice))
	if err != nil {
		log.Errorf("TTS generation failed: %v", err)
		sentryhelper.CaptureException(ctx, err)
		manager.SendError(interaction, "TTS generation failed: "+err.Error(), true)
		return
	}

	// Convert to Discord format (48kHz stereo) via FFmpeg
	samples, convErr := audio.ConvertTTSToDiscord(audioBytes)
	if convErr != nil {
		log.Errorf("TTS audio conversion failed: %v", convErr)
		sentryhelper.CaptureException(ctx, convErr)
		manager.SendError(interaction, "Audio conversion failed: "+convErr.Error(), true)
		return
	}
	ttsPlayback := &audio.TTSPlayback{Samples: samples}

	// Get the voice connection
	player.VoiceChannelMutex.RLock()
	vc := player.VoiceConnection
	player.VoiceChannelMutex.RUnlock()

	if vc == nil {
		manager.SendError(interaction, "Not connected to a voice channel", true)
		return
	}

	// Create a temporary Opus encoder (matches player.go settings)
	encoder, err := opus.NewEncoder(48000, 2, opus.AppAudio)
	if err != nil {
		log.Errorf("Error creating opus encoder: %v", err)
		sentryhelper.CaptureException(ctx, err)
		manager.SendError(interaction, "Error creating audio encoder", true)
		return
	}
	// Important: We must use the same bit depth and complexity as the main player
	// for consistency.
	encoder.SetBitrateToMax() // Explicit bitrate
	encoder.SetComplexity(10)

	if player.Player.IsPlaying() {
		manager.SendError(interaction, "Stop the music before previewing a voice", true)
		return
	}

	// Play TTS frames through the voice connection
	vc.Speaking(true)
	time.Sleep(50 * time.Millisecond)

	frameBuf := make([]int16, 960*2)
	opusBuf := make([]byte, 960*4)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	for ttsPlayback.ReadFrame(frameBuf) {
		encoded, encErr := encoder.Encode(frameBuf, opusBuf)
		if encErr != nil {
			log.Warnf("Error encoding TTS frame: %v", encErr)
			break
		}
		// Copy the encoded data: opusBuf is reused each iteration, but
		// OpusSend is buffered (100 frames) so unconsumed slices would
		// all alias the same memory without a copy.
		frame := make([]byte, encoded)
		copy(frame, opusBuf[:encoded])
		<-ticker.C
		if !trySendOpus(vc, frame) {
			break
		}
	}

	vc.Speaking(false)

	// Send followup message with the voice name and the script text
	manager.SendRequest(interaction, fmt.Sprintf("🎙️ Voice preview (**%s**): *%s*", voice, script), false)
}

func (manager *Manager) handleVoices(interaction *Interaction) Response {
	guildID := interaction.GuildID
	player := manager.Controller.GetPlayer(guildID)

	provider := tts.Get()
	if provider == nil {
		return Response{
			Type: 4,
			Data: ResponseData{
				Content: "TTS provider not configured.",
				Flags:   64,
			},
		}
	}

	currentVoice := player.GetAnnounceVoice()
	if currentVoice == "" && player.DB != nil {
		if v, _ := player.DB.GetGuildSetting(guildID, "announce_voice"); v != "" {
			currentVoice = v
		}
	}
	if currentVoice == "" {
		currentVoice = provider.DefaultVoice()
	}

	var msg strings.Builder
	msg.WriteString(fmt.Sprintf("🎙️ **Available TTS Voices** — %s (current: **%s**)\n", provider.Name(), currentVoice))
	for i, v := range provider.Voices() {
		if strings.EqualFold(v, currentVoice) {
			msg.WriteString(fmt.Sprintf("`%2d.` **%s** ← active\n", i+1, v))
		} else {
			msg.WriteString(fmt.Sprintf("`%2d.` %s\n", i+1, v))
		}
	}
	msg.WriteString("\nUse `/announce voice:<name>` to switch")

	return Response{
		Type: 4,
		Data: ResponseData{
			Content: msg.String(),
			Flags:   64,
		},
	}
}

// trySendOpus sends opus data to the voice connection, recovering from panics
// caused by sending on a closed channel (voice disconnected mid-playback).
func trySendOpus(vc *discordgo.VoiceConnection, data []byte) (sent bool) {
	defer func() {
		if r := recover(); r != nil {
			sent = false
		}
	}()
	vc.OpusSend <- data
	return true
}
