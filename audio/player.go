package audio

import (
	"beatbot/diagnostics"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"

	sentry "github.com/getsentry/sentry-go"

	"github.com/bwmarrin/discordgo"
	"gopkg.in/hraban/opus.v2"
)

// TTSConsumer is the interface Player uses to consume pre-generated TTS
// at song transitions. The controller's PlaybackState implements this.
type TTSConsumer interface {
	ConsumeTTS() *TTSPlayback
	HasTTS() bool
}

type playbackCommandKind uint8

const (
	playbackPause playbackCommandKind = iota + 1
	playbackResume
)

type playbackCommand struct {
	kind playbackCommandKind
}

const playbackCommandBuffer = 32

// PlaybackRequest is an audio-owned, per-admission stop handle. It lets a
// caller stop exactly one playback admission without stopping a newer one: the
// handle is only honored while it is still the active admission. RequestStop is
// safe to call from any goroutine and acquires no Player locks, so it can fence
// a startup that has been admitted but has not yet bound.
type PlaybackRequest struct {
	stopped atomic.Bool
}

// RequestStop marks this admission stopped. It is lock-free and idempotent.
func (r *PlaybackRequest) RequestStop() {
	if r == nil {
		return
	}
	r.stopped.Store(true)
}

// IsStopped reports whether this admission was explicitly stopped.
func (r *PlaybackRequest) IsStopped() bool {
	return r != nil && r.stopped.Load()
}

type Player struct {
	diagnosticGuildID          uint64 // set before the player is published
	Notifications              chan PlaybackNotification
	logger                     *log.Entry
	encoder                    *opus.Encoder
	ttsEncoder                 *opus.Encoder
	paused                     atomic.Bool
	stopping                   atomic.Bool
	playing                    atomic.Bool
	volume                     atomic.Int32
	fadeOutRemaining           atomic.Int32 // loop-owned fade state, published for tests/observers
	mutex                      sync.Mutex
	activeMu                   sync.Mutex
	activeDone                 chan struct{}
	activeRequest              *PlaybackRequest // protected by activeMu; exact owning admission
	stopSignal                 chan struct{}
	activeEpoch                uint64
	playbackInvocationSequence uint64 // incremented under activeMu for every playback invocation
	activePlaybackInvocationID uint64
	commandMu                  sync.Mutex // orders concurrent pause/resume requests before enqueue
	activeCommands             chan playbackCommand
	activeCanPause             bool // protected by activeMu; false for announcements/transitions
	playbackStartTime          time.Time
	playbackPosition           atomic.Int64 // microseconds
	recoveryEpoch              uint64       // protected by activeMu; last song invocation
	recoveryVideoID            string       // protected by activeMu
	recoveryInvocationID       uint64       // protected by activeMu
	ttsConsumer                TTSConsumer  // reads pre-generated TTS for song transitions
}

func NewPlayer() (*Player, error) {
	encoder, err := opus.NewEncoder(48000, 2, opus.AppAudio)
	if err != nil {
		sentry.CaptureException(err)
		return nil, err
	}

	encoder.SetComplexity(10)
	encoder.SetBitrateToMax()

	ttsEncoder, err := opus.NewEncoder(48000, 2, opus.AppAudio)
	if err != nil {
		sentry.CaptureException(err)
		return nil, err
	}

	ttsEncoder.SetComplexity(10)
	ttsEncoder.SetBitrateToMax()

	player := &Player{
		Notifications: make(chan PlaybackNotification, 100),
		logger: log.WithFields(log.Fields{
			"module": "player",
		}),
		encoder:    encoder,
		ttsEncoder: ttsEncoder,
		mutex:      sync.Mutex{},
	}
	player.paused.Store(false)
	player.stopping.Store(false)
	player.volume.Store(100) // default to 100% volume
	return player, nil
}

// SetDiagnosticGuildID identifies the guild in incident records. Call before playback starts.
func (p *Player) SetDiagnosticGuildID(guildID uint64) {
	p.diagnosticGuildID = guildID
}

// recordFrameFailure suppresses expected stop and cancellation paths.
func (p *Player) recordFrameFailure(ctx context.Context, stop <-chan struct{}, reason string, vc *discordgo.VoiceConnection) {
	if ctx.Err() != nil || p.stopping.Load() {
		return
	}
	select {
	case <-stop:
		return
	default:
	}
	diagnostics.RecordFrameSendFailure(p.diagnosticGuildID, reason, len(vc.OpusSend), cap(vc.OpusSend))
}

func (p *Player) Play(ctx context.Context, data *LoadResult, voiceChannel *discordgo.VoiceConnection) error {
	return p.PlayWithEpoch(ctx, data, voiceChannel, 0)
}

func (p *Player) PlayWithEpoch(ctx context.Context, data *LoadResult, voiceChannel *discordgo.VoiceConnection, epoch uint64) error {
	return p.PlayWithRequest(ctx, data, voiceChannel, epoch, nil)
}

// PlayWithRequest is the per-admission form of PlayWithEpoch. A non-nil request
// owns this admission: a request already stopped before bind is refused (never
// starts), and StopPlaybackRequest stops only this admission.
func (p *Player) PlayWithRequest(ctx context.Context, data *LoadResult, voiceChannel *discordgo.VoiceConnection, epoch uint64, request *PlaybackRequest) error {
	// Start tracing span for the playback session
	span := sentry.StartSpan(ctx, "audio.playback")
	span.Description = "Audio playback session"
	span.SetTag("video_id", data.VideoID)
	span.SetTag("title", data.Title)

	p.mutex.Lock()
	if err := ctx.Err(); err != nil {
		p.mutex.Unlock()
		span.Finish()
		return err
	}
	// Clear the previous invocation's stop state before publishing this
	// admission. A targeted stop after activeRequest is visible must not be
	// overwritten by startup initialization.
	p.stopping.Store(false)
	p.activeMu.Lock()
	if request.IsStopped() {
		// A stop that raced admission must win before any bind or audio output.
		p.activeMu.Unlock()
		p.mutex.Unlock()
		span.Finish()
		return nil
	}
	p.activeRequest = request
	done := make(chan struct{})
	stop := make(chan struct{})
	p.activeDone = done
	p.stopSignal = stop
	p.activeEpoch = epoch
	p.recoveryEpoch = epoch
	p.recoveryVideoID = data.VideoID
	p.playbackPosition.Store(data.StartOffset.Microseconds())
	p.playbackInvocationSequence++
	p.activePlaybackInvocationID = p.playbackInvocationSequence
	p.recoveryInvocationID = p.activePlaybackInvocationID
	commands := make(chan playbackCommand, playbackCommandBuffer)
	p.activeCommands = commands
	p.activeCanPause = true
	p.activeMu.Unlock()

	defer func() {
		// Recover from send on closed channel (voice connection closed during playback)
		if r := recover(); r != nil {
			p.logger.Warnf("Recovered from panic during playback: %v", r)
			sentry.CaptureMessage(fmt.Sprintf("Recovered from playback panic: %v", r))
		}
		p.paused.Store(false)
		p.fadeOutRemaining.Store(0)
		p.playing.Store(false)
		p.mutex.Unlock()
		span.Finish()
		p.activeMu.Lock()
		close(done)
		if p.activeDone == done {
			p.activeDone = nil
			p.activeRequest = nil
			p.stopSignal = nil
			p.activeCommands = nil
			p.activeCanPause = false
			p.activePlaybackInvocationID = 0
		}
		p.activeMu.Unlock()
	}()

	p.playing.Store(true)
	p.paused.Store(false)
	p.fadeOutRemaining.Store(0)
	// Initialize position tracking
	p.playbackStartTime = time.Now()
	firstPacket := true
	buffer := make([]int16, 960*2)
	rawBuf := make([]byte, 960*2*2)
	opusBuffer := make([]byte, 960*4)
	var frameCount uint64
	var maxEncodeNanos int64
	var pauseAnnounced bool
	paused := false

	// Prime the voice connection before streaming
	p.logger.Debug("Setting Speaking(true) to prime voice connection")
	voiceChannel.Speaking(true)

	// Small delay to let Discord prepare its pipeline
	time.Sleep(50 * time.Millisecond)
	p.logger.Debug("Starting audio stream")

	for {
		// The playback loop is the sole owner of pause state and fade progress.
		// Drain queued commands in FIFO order so a rapid Pause/Resume/Pause
		// sequence settles on the final request without atomic lost updates.
		for {
			select {
			case command := <-commands:
				p.applyPlaybackCommand(ctx, stop, epoch, command, &paused, &pauseAnnounced)
			default:
				goto commandsDrained
			}
		}
	commandsDrained:
		if p.stopping.Load() && paused {
			paused = false
			p.paused.Store(false)
			p.fadeOutRemaining.Store(0)
		}
		if p.stopping.Load() && pauseAnnounced {
			pauseAnnounced = false
		}

		// Handle fade-out when pausing or stopping
		if p.fadeOutRemaining.Load() > 0 {
			_, err := io.ReadFull(data.ffmpegOut, rawBuf)
			if err != nil {
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					p.fadeOutRemaining.Store(0)
					if p.stopping.Load() {
						p.logger.Debug("EOF during fade-out, stopping playback")
						p.notifyStopSilenced(ctx, epoch, data.VideoID, voiceChannel, true)
						span.Status = sentry.SpanStatusCanceled
						return nil
					}
					continue
				}
				p.logger.Warnf("Error reading during fade-out: %v", err)
				sentry.CaptureException(err)
				continue
			}
			binary.Decode(rawBuf, binary.LittleEndian, buffer)

			// Apply fade-out multiplier (quartic fade — steeper than cubic,
			// drops to ~0.4% on the last frame for near-silent TTS transition).
			remaining := p.fadeOutRemaining.Load()
			t := float64(remaining) / 5.0
			fadeMultiplier := t * t * t * t
			for i := range buffer {
				sample := float64(buffer[i]) * fadeMultiplier
				if sample > 32767 {
					sample = 32767
				} else if sample < -32768 {
					sample = -32768
				}
				buffer[i] = int16(sample)
			}

			// Encode and send
			encoded, err := p.encoder.Encode(buffer, opusBuffer)
			if err != nil {
				p.logger.Warnf("Error encoding during fade-out: %v", err)
				sentry.CaptureException(err)
			} else {
				frame := make([]byte, encoded)
				copy(frame, opusBuffer[:encoded])
				if !safeSendOpusStop(voiceChannel, nil, ctx.Done(), frame) {
					if p.stopping.Load() && ctx.Err() == nil {
						p.notifyStopSilenced(ctx, epoch, data.VideoID, voiceChannel, false)
						return nil
					}
					// Record fade frame send failure: reason + channel depth/capacity.
					p.recordFrameFailure(ctx, stop, "fade", voiceChannel)
					p.notifyVoiceFailure(ctx, epoch, data.VideoID)
					return nil
				}
			}

			p.fadeOutRemaining.Add(-1)

			// If we were stopping and fade-out is complete, exit
			if p.stopping.Load() && p.fadeOutRemaining.Load() == 0 {
				p.logger.Debug("Fade-out complete, stopping playback")
				p.notifyStopSilenced(ctx, epoch, data.VideoID, voiceChannel, true)
				span.Status = sentry.SpanStatusCanceled
				return nil
			}

			time.Sleep(20 * time.Millisecond)
			continue
		}

		// Check if we should start fade-out for stop
		if p.stopping.Load() && p.fadeOutRemaining.Load() == 0 {
			p.logger.Debug("Stop requested, starting fade-out")
			p.fadeOutRemaining.Store(5)
			continue
		}

		if paused {
			// Discord's sender marks speaking true for every packet, including
			// silence. Drain the fade and stop sending while paused.
			if !pauseAnnounced {
				if !waitForOpusDrainOrCommand(ctx, stop, voiceChannel, commands, func(command playbackCommand) bool {
					p.applyPlaybackCommand(ctx, stop, epoch, command, &paused, &pauseAnnounced)
					return paused
				}) {
					if ctx.Err() != nil {
						return nil
					}
					if p.stopping.Load() && ctx.Err() == nil {
						continue
					}
					if !paused {
						continue
					}
					// Record pause drain failure: reason + channel depth/capacity.
					p.recordFrameFailure(ctx, stop, "pause_drain", voiceChannel)
					p.notifyVoiceFailure(ctx, epoch, data.VideoID)
					return nil
				}
				if paused && !p.stopping.Load() {
					pauseAnnounced = p.notify(ctx, stop, PlaybackNotification{PlaybackEpoch: epoch, Event: PlaybackPaused})
				}
			}
			if paused {
				select {
				case <-ctx.Done():
					return nil
				case <-stop:
					continue
				case command := <-commands:
					p.applyPlaybackCommand(ctx, stop, epoch, command, &paused, &pauseAnnounced)
				case <-time.After(20 * time.Millisecond):
				}
				continue
			}
		}

		var attempts int
		for attempts < 3 {
			n, err := io.ReadFull(data.ffmpegOut, rawBuf)
			if err == io.ErrUnexpectedEOF && n > 0 {
				// Keep the final partial PCM frame instead of dropping the song tail.
				clear(rawBuf[n:])
				err = nil
			}
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				// Queue the transition only after all music frames; the voice sender
				// preserves their order even when its channel is buffered.
				// Once the song has reached EOF, controls must not claim to pause a
				// transition announcement or a completion that is already draining.
				p.setActiveCanPause(false)
				if p.ttsConsumer != nil && !p.stopping.Load() {
					if tts := p.ttsConsumer.ConsumeTTS(); tts != nil {
						if !p.playTransition(ctx, tts, voiceChannel, stop, epoch) {
							if p.stopping.Load() && ctx.Err() == nil {
								p.notifyStopSilenced(ctx, epoch, data.VideoID, voiceChannel, true)
								return nil
							}
							p.notifyVoiceFailure(ctx, epoch, data.VideoID)
							return nil
						}
					}
				}
				// Do not signal playback complete while queued audio is still being
				// transmitted; the listener turns Discord speaking off on completion.
				if !waitForOpusDrain(ctx, stop, voiceChannel) {
					if p.stopping.Load() && ctx.Err() == nil {
						p.notifyStopSilenced(ctx, epoch, data.VideoID, voiceChannel, true)
						return nil
					}
					// Record completion drain failure: reason + channel depth/capacity.
					p.recordFrameFailure(ctx, stop, "completion", voiceChannel)
					p.notifyVoiceFailure(ctx, epoch, data.VideoID)
					return nil
				}
				p.logger.Trace("Reached end of audio stream")
				span.Status = sentry.SpanStatusOK
				p.notify(ctx, stop, PlaybackNotification{
					PlaybackEpoch: epoch,
					Event:         PlaybackCompleted,
					VideoID:       &data.VideoID,
				})
				return nil
			}
			if err != nil {
				attempts++
				p.logger.Warnf("Error reading from buffer (attempt %d/3): %v", attempts, err)
				sentry.CaptureException(err)
				if attempts == 3 {
					span.Status = sentry.SpanStatusInternalError
					p.notify(ctx, stop, PlaybackNotification{
						PlaybackEpoch: epoch,
						Event:         PlaybackError,
						VideoID:       &data.VideoID,
						Error:         &err,
					})
					return err
				}
				continue
			}
			break
		}
		binary.Decode(rawBuf, binary.LittleEndian, buffer)

		if firstPacket {
			p.notify(ctx, stop, PlaybackNotification{
				PlaybackEpoch: epoch,
				Event:         PlaybackStarted,
				VideoID:       &data.VideoID,
			})
			firstPacket = false
		}

		vol := int(p.volume.Load())
		if vol != 100 {
			for i := range buffer {
				sample := float64(buffer[i]) * float64(vol) / 100.0
				// clamp
				if sample > 32767 {
					sample = 32767
				} else if sample < -32768 {
					sample = -32768
				}
				buffer[i] = int16(sample)
			}
		}

		encStart := time.Now()
		encoded, err := p.encoder.Encode(buffer, opusBuffer)
		encNanos := time.Since(encStart).Nanoseconds()
		if encNanos > maxEncodeNanos {
			maxEncodeNanos = encNanos
		}
		if err != nil {
			p.logger.Warnf("Error encoding to opus: %v", err)
			sentry.CaptureException(err)
			p.notify(ctx, stop, PlaybackNotification{
				PlaybackEpoch: epoch,
				Event:         PlaybackError,
				VideoID:       &data.VideoID,
				Error:         &err,
			})
			continue
		}

		frameCount++
		if frameCount%500 == 0 {
			p.logger.Debugf("[frame-diag] frames=%d buf_depth=%d/%d encode_max_ns=%d pos=%s",
				frameCount, len(voiceChannel.OpusSend), cap(voiceChannel.OpusSend),
				maxEncodeNanos, p.GetPosition())
			maxEncodeNanos = 0
		}

		frame := make([]byte, encoded)
		copy(frame, opusBuffer[:encoded])
		if !safeSendOpusStop(voiceChannel, stop, ctx.Done(), frame) {
			if p.stopping.Load() && ctx.Err() == nil {
				// A user stop interrupts a blocked normal send so the next loop
				// can transmit the existing five-frame fade.
				continue
			}
			// Record frame send failure: only on genuine failure, not user stop.
			// The player carries the guild ID assigned by the controller.
			p.recordFrameFailure(ctx, stop, "normal", voiceChannel)
			p.notifyVoiceFailure(ctx, epoch, data.VideoID)
			span.Status = sentry.SpanStatusCanceled
			return nil
		}
		if !paused && !p.stopping.Load() {
			p.playbackPosition.Add(20000)
		}
	}
}

// notifyVoiceFailure asks the controller to recover a dead voice sender, but
// user stops and invalidated playback sessions must never initiate recovery.
func (p *Player) notifyVoiceFailure(ctx context.Context, epoch uint64, videoID string) {
	if p.stopping.Load() || ctx.Err() != nil {
		return
	}
	p.notify(ctx, nil, PlaybackNotification{PlaybackEpoch: epoch, Event: PlaybackVoiceFailure, VideoID: &videoID})
}

func (p *Player) applyPlaybackCommand(ctx context.Context, stop <-chan struct{}, epoch uint64, command playbackCommand, paused, pauseAnnounced *bool) {
	if p.stopping.Load() {
		return
	}
	switch command.kind {
	case playbackPause:
		if !*paused {
			*paused = true
			p.paused.Store(true)
			p.fadeOutRemaining.Store(5)
		}
	case playbackResume:
		if *paused {
			*paused = false
			p.paused.Store(false)
			p.fadeOutRemaining.Store(0)
			if *pauseAnnounced {
				p.notify(ctx, stop, PlaybackNotification{PlaybackEpoch: epoch, Event: PlaybackResumed})
				*pauseAnnounced = false
			}
		}
	}
}

// Pause queues a bounded, ordered pause request for the active song. The
// return value means the request was accepted; PlaybackPaused is emitted only
// after its fade has drained from Discord's buffered voice sender.
func (p *Player) Pause(ctx context.Context) bool {
	return p.enqueuePlaybackCommand(ctx, playbackPause)
}

// Resume queues a bounded, ordered resume request for the active song. A
// resume interrupts the pause-drain wait as soon as the playback loop handles it.
func (p *Player) Resume(ctx context.Context) bool {
	return p.enqueuePlaybackCommand(ctx, playbackResume)
}

func (p *Player) enqueuePlaybackCommand(ctx context.Context, kind playbackCommandKind) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	p.commandMu.Lock()
	defer p.commandMu.Unlock()

	p.activeMu.Lock()
	commands := p.activeCommands
	active := p.activeDone != nil && p.activeCanPause && p.playing.Load() && !p.stopping.Load()
	p.activeMu.Unlock()
	if !active || commands == nil {
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	select {
	case commands <- playbackCommand{kind: kind}:
		return true
	case <-ctx.Done():
		return false
	default:
		return false
	}
}

func (p *Player) setActiveCanPause(canPause bool) {
	p.commandMu.Lock()
	defer p.commandMu.Unlock()
	p.activeMu.Lock()
	if p.activeDone != nil {
		p.activeCanPause = canPause
	}
	p.activeMu.Unlock()
}

// notify cannot strand playback when its consumer stops or recovery cancels it.
func (p *Player) notify(ctx context.Context, stop <-chan struct{}, event PlaybackNotification) bool {
	p.activeMu.Lock()
	if event.PlaybackInvocationID == 0 {
		event.PlaybackInvocationID = p.activePlaybackInvocationID
	}
	p.activeMu.Unlock()
	select {
	case p.Notifications <- event:
		return true
	case <-ctx.Done():
		return false
	case <-stop:
		return false
	}
}

// notifyStopSilenced sends a bounded, invocation-fenced speaking=false intent
// after stop fade frames. It cannot hold the Player mutex indefinitely if the
// notification consumer is stalled.
func (p *Player) notifyStopSilenced(ctx context.Context, epoch uint64, videoID string, vc *discordgo.VoiceConnection, drain bool) {
	if drain && !waitForOpusDrainAfterStop(ctx, vc) {
		p.logger.Warn("Timed out draining stop audio before speaking reset")
	}
	event := PlaybackNotification{
		PlaybackEpoch: epoch,
		Event:         PlaybackSilenced,
		VideoID:       &videoID,
	}
	p.activeMu.Lock()
	event.PlaybackInvocationID = p.activePlaybackInvocationID
	p.activeMu.Unlock()
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case p.Notifications <- event:
	case <-ctx.Done():
	case <-timer.C:
		p.logger.Warn("Timed out queuing post-stop speaking reset")
	}
}

// Stop has already closed its interruption signal by this point. Let buffered
// fade frames drain for a bounded interval before asking Discord to clear its
// speaking indicator; a stuck sender must never hold WaitStopped indefinitely.
func waitForOpusDrainAfterStop(ctx context.Context, vc *discordgo.VoiceConnection) bool {
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if len(vc.OpusSend) == 0 {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return false
		case <-ticker.C:
		}
	}
}

// amplifySamples multiplies each int16 sample by factor and clamps to int16 range.
// Used to boost TTS volume so it cuts through clearly over music.
const ttsVolumeBoost = 4.0

func amplifySamples(buf []int16, factor float64) {
	for i := range buf {
		sample := float64(buf[i]) * factor
		if sample > 32767 {
			sample = 32767
		} else if sample < -32768 {
			sample = -32768
		}
		buf[i] = int16(sample)
	}
}

// playTransition appends speech after the final music frame without discarding audio.
func (p *Player) playTransition(ctx context.Context, tts *TTSPlayback, vc *discordgo.VoiceConnection, stop <-chan struct{}, epoch uint64) bool {
	frameBuf := make([]int16, 960*2)
	opusBuf := make([]byte, 960*4)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for tts.ReadFrame(frameBuf) {
		if p.stopping.Load() {
			return false
		}
		amplifySamples(frameBuf, ttsVolumeBoost)
		encoded, err := p.ttsEncoder.Encode(frameBuf, opusBuf)
		if err != nil {
			p.logger.Warnf("Error encoding transition: %v", err)
			return false
		}
		frame := append([]byte(nil), opusBuf[:encoded]...)
		if !safeSendOpusStop(vc, stop, ctx.Done(), frame) {
			// Record transition frame send failure: reason + channel depth/capacity.
			p.recordFrameFailure(ctx, stop, "transition", vc)
			return false
		}
		<-ticker.C
	}
	return !p.stopping.Load()
}

// waitForOpusDrain keeps completion from cutting off buffered final frames.
// It is bounded and cancelable if the voice sender has stopped draining.
func waitForOpusDrain(ctx context.Context, stop <-chan struct{}, vc *discordgo.VoiceConnection) bool {
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-stop:
			return false
		case <-deadline.C:
			return false
		case <-ticker.C:
			if len(vc.OpusSend) == 0 {
				return true
			}
		}
	}
}

// waitForOpusDrainOrCommand drains a pause fade without preventing a queued
// Resume from taking effect. It returns false for cancellation, stop, sender
// failure, or when a command leaves the paused state.
func waitForOpusDrainOrCommand(ctx context.Context, stop <-chan struct{}, vc *discordgo.VoiceConnection, commands <-chan playbackCommand, apply func(playbackCommand) bool) bool {
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-stop:
			return false
		case <-deadline.C:
			return false
		case command := <-commands:
			if !apply(command) {
				return false
			}
		case <-ticker.C:
			if len(vc.OpusSend) == 0 {
				return true
			}
		}
	}
}

// safeSendOpus sends opus data to the voice connection.
// Returns false on a closed or stalled voice channel. A disconnected voice
// sender can stop draining without closing OpusSend, so an unbounded send can
// otherwise hold the player lock forever and prevent recovery.
func safeSendOpus(vc *discordgo.VoiceConnection, data []byte) bool {
	return safeSendOpusStop(vc, nil, nil, data)
}

func safeSendOpusStop(vc *discordgo.VoiceConnection, stop, canceled <-chan struct{}, data []byte) (sent bool) {
	defer func() {
		if r := recover(); r != nil {
			sent = false
		}
	}()
	// Cancellation prevents an obsolete invocation from sending another frame.
	select {
	case <-canceled:
		return false
	default:
	}
	// Reject a stop signal already closed at this precheck. A stop that closes
	// afterward can race a subsequent send select and permit one frame.
	select {
	case <-stop:
		return false
	default:
	}
	select {
	case vc.OpusSend <- data:
		return true
	default:
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case vc.OpusSend <- data:
		return true
	case <-timer.C:
		return false
	case <-stop:
		return false
	case <-canceled:
		return false
	}
}

func (p *Player) SetTTSConsumer(c TTSConsumer) {
	p.ttsConsumer = c
}

func (p *Player) PlayAnnouncement(tts *TTSPlayback, vc *discordgo.VoiceConnection) error {
	return p.PlayAnnouncementWithEpoch(context.Background(), tts, vc, 0)
}

// PlayAnnouncementWithEpoch participates in the same playback lifetime as songs,
// so recovery can cancel and wait for a standalone announcement too.
func (p *Player) PlayAnnouncementWithEpoch(ctx context.Context, tts *TTSPlayback, vc *discordgo.VoiceConnection, epoch uint64) error {
	return p.PlayAnnouncementWithRequest(ctx, tts, vc, epoch, nil)
}

// PlayAnnouncementWithRequest is the per-admission form of
// PlayAnnouncementWithEpoch. A stopped request is refused before bind, and
// StopPlaybackRequest stops only this announcement admission.
func (p *Player) PlayAnnouncementWithRequest(ctx context.Context, tts *TTSPlayback, vc *discordgo.VoiceConnection, epoch uint64, request *PlaybackRequest) error {
	p.mutex.Lock()
	if err := ctx.Err(); err != nil {
		p.mutex.Unlock()
		return err
	}
	// Clear the previous invocation's stop state before publishing this
	// admission, for the same bind/stop ordering as song playback.
	p.stopping.Store(false)
	p.activeMu.Lock()
	if request.IsStopped() {
		p.activeMu.Unlock()
		p.mutex.Unlock()
		return nil
	}
	p.activeRequest = request
	done := make(chan struct{})
	stop := make(chan struct{})
	p.activeDone, p.stopSignal, p.activeEpoch = done, stop, epoch
	p.playbackInvocationSequence++
	p.activePlaybackInvocationID = p.playbackInvocationSequence
	p.activeCommands = nil
	p.activeCanPause = false
	p.activeMu.Unlock()
	p.playing.Store(true)
	p.paused.Store(false)
	p.fadeOutRemaining.Store(0)
	defer func() {
		vc.Speaking(false)
		p.playing.Store(false)
		p.mutex.Unlock()
		p.activeMu.Lock()
		close(done)
		if p.activeDone == done {
			p.activeDone = nil
			p.activeRequest = nil
			p.stopSignal = nil
			p.activeCommands = nil
			p.activeCanPause = false
			p.activePlaybackInvocationID = 0
		}
		p.activeMu.Unlock()
	}()
	if err := vc.Speaking(true); err != nil {
		return err
	}
	timer := time.NewTimer(50 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return ctx.Err()
	case <-stop:
		return nil
	}
	if p.playTransition(ctx, tts, vc, stop, epoch) {
		waitForOpusDrain(ctx, stop, vc)
	}
	return ctx.Err()
}

func (p *Player) Stop() {
	p.logger.Info("Stopping playback - will fade out")
	p.stopping.Store(true)
	p.activeMu.Lock()
	if p.stopSignal != nil {
		close(p.stopSignal)
		p.stopSignal = nil
	}
	p.activeMu.Unlock()
}

// StopPlaybackRequest stops exactly the admission owned by request. If request
// is not the active admission (not yet bound, already finished, or superseded by
// a newer admission), only the pre-bind flag is set, so a newer admission is
// never stopped by a stale handle.
func (p *Player) StopPlaybackRequest(request *PlaybackRequest) {
	if request == nil {
		return
	}
	request.RequestStop()
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	if p.activeRequest != request {
		return
	}
	p.stopping.Store(true)
	if p.stopSignal != nil {
		close(p.stopSignal)
		p.stopSignal = nil
	}
}

// ActiveInvocation snapshots the currently bound invocation, or zero if idle.
func (p *Player) ActiveInvocation() uint64 {
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	return p.activePlaybackInvocationID
}

// WaitStopped waits until the active playback invocation has released its lock.
func (p *Player) WaitStopped(ctx context.Context) error {
	p.activeMu.Lock()
	done := p.activeDone
	p.activeMu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Player) IsPlaying() bool {
	return p.playing.Load()
}

func (p *Player) IsPaused() bool {
	return p.paused.Load()
}

func (p *Player) SetPlaying(v bool) {
	p.playing.Store(v)
}

func (p *Player) SetPaused(v bool) {
	p.paused.Store(v)
}

func (p *Player) SetVolume(volume int) {
	if volume < 0 {
		volume = 0
	}
	if volume > 150 {
		volume = 150
	}
	p.volume.Store(int32(volume))
}

func (p *Player) GetVolume() int {
	return int(p.volume.Load())
}

func (p *Player) GetPosition() time.Duration {
	if !p.playing.Load() {
		return 0
	}

	microseconds := p.playbackPosition.Load()
	return time.Duration(microseconds) * time.Microsecond
}

// RecoveryPosition retains the last song position after its player exits.
// It is a send-queue position, not confirmation that listeners heard audio.
func (p *Player) RecoveryPosition(epoch, invocationID uint64, videoID string) (time.Duration, bool) {
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	if invocationID == 0 || p.recoveryEpoch != epoch || p.recoveryInvocationID != invocationID || p.recoveryVideoID != videoID {
		return 0, false
	}
	return time.Duration(p.playbackPosition.Load()) * time.Microsecond, true
}
