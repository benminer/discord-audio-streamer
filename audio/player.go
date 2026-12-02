package audio

import (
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

type Player struct {
	Notifications     chan PlaybackNotification
	logger            *log.Entry
	encoder           *opus.Encoder
	ttsEncoder        *opus.Encoder
	paused            atomic.Bool
	stopping          atomic.Bool
	playing           atomic.Bool
	volume            atomic.Int32
	fadeOutRemaining  atomic.Int32
	mutex             sync.Mutex
	activeMu          sync.Mutex
	activeDone        chan struct{}
	stopSignal        chan struct{}
	activeEpoch       uint64
	playbackStartTime time.Time
	playbackPosition  atomic.Int64 // microseconds
	silenceBuffer     []int16      // Pre-allocated for pause loop
	silenceOpus       []byte       // Pre-allocated for pause loop
	ttsConsumer       TTSConsumer  // reads pre-generated TTS for song transitions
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
		encoder:       encoder,
		ttsEncoder:    ttsEncoder,
		mutex:         sync.Mutex{},
		silenceBuffer: make([]int16, 960*2),
		silenceOpus:   make([]byte, 960*4),
	}
	player.paused.Store(false)
	player.stopping.Store(false)
	player.volume.Store(100) // default to 100% volume
	return player, nil
}

func (p *Player) Play(ctx context.Context, data *LoadResult, voiceChannel *discordgo.VoiceConnection) error {
	return p.PlayWithEpoch(ctx, data, voiceChannel, 0)
}

func (p *Player) PlayWithEpoch(ctx context.Context, data *LoadResult, voiceChannel *discordgo.VoiceConnection, epoch uint64) error {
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
	p.activeMu.Lock()
	done := make(chan struct{})
	stop := make(chan struct{})
	p.activeDone = done
	p.stopSignal = stop
	p.activeEpoch = epoch
	p.activeMu.Unlock()

	defer func() {
		// Recover from send on closed channel (voice connection closed during playback)
		if r := recover(); r != nil {
			p.logger.Warnf("Recovered from panic during playback: %v", r)
			sentry.CaptureMessage(fmt.Sprintf("Recovered from playback panic: %v", r))
		}
		p.playing.Store(false)
		p.mutex.Unlock()
		span.Finish()
		p.activeMu.Lock()
		close(done)
		if p.activeDone == done {
			p.activeDone = nil
			p.stopSignal = nil
		}
		p.activeMu.Unlock()
	}()

	p.playing.Store(true)
	p.stopping.Store(false)
	p.paused.Store(false)
	p.fadeOutRemaining.Store(0)
	// Initialize position tracking
	p.playbackStartTime = time.Now()
	p.playbackPosition.Store(0)
	firstPacket := true
	buffer := make([]int16, 960*2)
	rawBuf := make([]byte, 960*2*2)
	opusBuffer := make([]byte, 960*4)
	var frameCount uint64
	var maxEncodeNanos int64

	// Prime the voice connection before streaming
	p.logger.Debug("Setting Speaking(true) to prime voice connection")
	voiceChannel.Speaking(true)

	// Small delay to let Discord prepare its pipeline
	time.Sleep(50 * time.Millisecond)
	p.logger.Debug("Starting audio stream")

	for {
		// Handle fade-out when pausing or stopping
		if p.fadeOutRemaining.Load() > 0 {
			_, err := io.ReadFull(data.ffmpegOut, rawBuf)
			if err != nil {
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					p.fadeOutRemaining.Store(0)
					if p.stopping.Load() {
						p.logger.Debug("EOF during fade-out, stopping playback")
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
					p.notifyVoiceFailure(ctx, epoch, data.VideoID)
					return nil
				}
			}

			p.fadeOutRemaining.Add(-1)

			// If we were stopping and fade-out is complete, exit
			if p.stopping.Load() && p.fadeOutRemaining.Load() == 0 {
				p.logger.Debug("Fade-out complete, stopping playback")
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

		if p.paused.Load() {
			// If a stop was requested while paused, unblock so the stopping
			// check below can run its fade-out and exit cleanly.
			if p.stopping.Load() {
				p.logger.Debug("Stop requested while paused, exiting pause loop")
				p.paused.Store(false)
				continue
			}

			// Send silence frame to maintain stream continuity.
			// Do NOT read from the audio buffer here - the song is fully
			// memory-buffered, so there's no pipe backpressure to relieve.
			// Reading during pause desynchronizes position tracking from
			// actual buffer state, causing TTS transitions to never trigger.
			encoded, err := p.encoder.Encode(p.silenceBuffer, p.silenceOpus)
			if err != nil {
				p.logger.Warnf("Error encoding silence during pause: %v", err)
				sentry.CaptureException(err)
			} else {
				if !safeSendOpusStop(voiceChannel, stop, ctx.Done(), p.silenceOpus[:encoded]) {
					if p.stopping.Load() && ctx.Err() == nil {
						continue
					}
					p.notifyVoiceFailure(ctx, epoch, data.VideoID)
					return nil
				}
			}

			time.Sleep(20 * time.Millisecond)
			continue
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
				if p.ttsConsumer != nil && !p.stopping.Load() {
					if tts := p.ttsConsumer.ConsumeTTS(); tts != nil && !p.playTransition(ctx, tts, voiceChannel, stop) {
						p.notifyVoiceFailure(ctx, epoch, data.VideoID)
						return nil
					}
				}
				// Do not signal playback complete while queued audio is still being
				// transmitted; the listener turns Discord speaking off on completion.
				if !waitForOpusDrain(ctx, stop, voiceChannel) {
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

		// Update position tracking BEFORE sending (each opus frame is 20ms)
		// This ensures position stays accurate even if send fails
		if !p.paused.Load() && !p.stopping.Load() {
			currentPos := p.playbackPosition.Load() + 20000 // 20ms in microseconds
			p.playbackPosition.Store(currentPos)
		}

		frame := make([]byte, encoded)
		copy(frame, opusBuffer[:encoded])
		if !safeSendOpusStop(voiceChannel, stop, ctx.Done(), frame) {
			if p.stopping.Load() && ctx.Err() == nil {
				// A user stop interrupts a blocked normal send so the next loop
				// can transmit the existing five-frame fade.
				continue
			}
			p.notifyVoiceFailure(ctx, epoch, data.VideoID)
			span.Status = sentry.SpanStatusCanceled
			return nil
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

// notify cannot strand playback when its consumer stops or recovery cancels it.
func (p *Player) notify(ctx context.Context, stop <-chan struct{}, event PlaybackNotification) {
	select {
	case p.Notifications <- event:
	case <-ctx.Done():
	case <-stop:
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
func (p *Player) playTransition(ctx context.Context, tts *TTSPlayback, vc *discordgo.VoiceConnection, stop <-chan struct{}) bool {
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
	p.mutex.Lock()
	if err := ctx.Err(); err != nil {
		p.mutex.Unlock()
		return err
	}
	p.activeMu.Lock()
	done := make(chan struct{})
	stop := make(chan struct{})
	p.activeDone, p.stopSignal, p.activeEpoch = done, stop, epoch
	p.activeMu.Unlock()
	p.stopping.Store(false)
	p.playing.Store(true)
	defer func() {
		vc.Speaking(false)
		p.playing.Store(false)
		p.mutex.Unlock()
		p.activeMu.Lock()
		close(done)
		if p.activeDone == done {
			p.activeDone = nil
			p.stopSignal = nil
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
	if p.playTransition(ctx, tts, vc, stop) {
		waitForOpusDrain(ctx, stop, vc)
	}
	return ctx.Err()
}

func (p *Player) Pause(ctx context.Context) {
	_ = ctx // ctx available for future Sentry tracing if needed
	p.logger.Info("Pausing playback - starting fade-out")
	if p.fadeOutRemaining.Load() == 0 {
		p.fadeOutRemaining.Store(5) // 5 frames = 100ms fade-out
	}
	// Position tracking automatically freezes when paused (checked in Play loop)
	p.paused.Store(true)
	p.activeMu.Lock()
	epoch := p.activeEpoch
	p.activeMu.Unlock()
	p.Notifications <- PlaybackNotification{
		PlaybackEpoch: epoch,
		Event:         PlaybackPaused,
	}
}

func (p *Player) Resume(ctx context.Context) {
	_ = ctx // ctx available for future Sentry tracing if needed
	p.logger.Info("Resuming playback")
	p.fadeOutRemaining.Store(0) // Cancel any ongoing fade-out
	// Position tracking automatically resumes when unpaused (checked in Play loop)
	p.paused.Store(false)
	p.activeMu.Lock()
	epoch := p.activeEpoch
	p.activeMu.Unlock()
	p.Notifications <- PlaybackNotification{
		PlaybackEpoch: epoch,
		Event:         PlaybackResumed,
	}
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
