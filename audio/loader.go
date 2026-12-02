package audio

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"time"

	sentry "github.com/getsentry/sentry-go"
	log "github.com/sirupsen/logrus"
)

type Loader struct {
	mutex               sync.Mutex
	completed           chan bool
	Notifications       chan PlaybackNotification
	canceled            chan bool
	logger              *log.Entry
	loadTimeoutOverride time.Duration // zero uses the production duration-based timeout
}

type LoadJob struct {
	PlaybackEpoch uint64
	LoadRequestID uint64
	URL           string
	VideoID       string
	Title         string
	Duration      time.Duration
	StartOffset   time.Duration
}

type LoadResult struct {
	PlaybackEpoch uint64
	LoadRequestID uint64
	ffmpegOut     io.ReadCloser
	VideoID       string
	Title         string
	Error         *error
	Duration      time.Duration
	StartOffset   time.Duration
}

func NewLoader() *Loader {
	return &Loader{
		Notifications: make(chan PlaybackNotification, 100),
		// Buffered(1): allows Cancel() to send without blocking even if Load()
		// hasn't reached its select yet. We drain any stale signal at the start
		// of each Load() call so it can't cancel the wrong invocation.
		canceled:  make(chan bool, 1),
		completed: make(chan bool),
		logger: log.WithFields(log.Fields{
			"module": "audio-loader",
		}),
	}
}

func (l *Loader) Load(ctx context.Context, job LoadJob) {
	l.logger.Debugf("starting load for %s", job.VideoID)

	// Start tracing span for the entire load operation
	span := sentry.StartSpan(ctx, "audio.load")
	span.Description = "Load audio via FFmpeg"
	span.SetTag("video_id", job.VideoID)
	span.SetTag("title", job.Title)

	l.mutex.Lock()
	defer func() {
		l.mutex.Unlock()
		select {
		case l.completed <- true:
		default:
		}
		span.Finish()
	}()

	if ctx.Err() != nil {
		return
	}

	// Drain any stale cancel signal left over from a previous Cancel() call
	// that arrived before a prior Load() reached its select. Without this,
	// a cancel meant for the previous load would abort this new one.
	select {
	case <-l.canceled:
		l.logger.Debugf("drained stale cancel signal before loading %s", job.VideoID)
	default:
	}

	l.Notifications <- PlaybackNotification{
		PlaybackEpoch: job.PlaybackEpoch,
		LoadRequestID: job.LoadRequestID,
		Event:         PlaybackLoading,
		VideoID:       &job.VideoID,
	}

	// Memory-based buffering approach:
	// - Loads entire audio into memory before playback starts
	// - More reliable than streaming (no partial reads, no mid-stream failures)
	// - Uses bytes.Buffer for efficient memory growth
	// - Go 1.24+ GC handles ~55MB allocations well without noticeable pauses
	// - Simpler player.go code with binary.Read()

	args := []string{}
	if job.StartOffset > 0 {
		args = append(args, "-ss", strconv.FormatFloat(job.StartOffset.Seconds(), 'f', 3, 64))
	}
	args = append(args, "-i", job.URL)
	args = append(args,
		"-f", "s16le",
		"-ar", "48000",
		"-ac", "2",
		"-af", "aresample=48000",
		"-loglevel", "error",
		"pipe:1")
	ffmpeg := exec.CommandContext(ctx, "ffmpeg", args...)
	ffmpeg.WaitDelay = time.Second

	var stderr bytes.Buffer
	ffmpeg.Stderr = &stderr

	// Get stdout pipe for reading
	stdout, err := ffmpeg.StdoutPipe()
	if err != nil {
		detailedErr := errors.New("failed to create stdout pipe: " + err.Error())
		log.Errorf("error creating pipe for %s: %v", job.VideoID, detailedErr)
		sentry.CaptureException(detailedErr)
		span.Status = sentry.SpanStatusInternalError
		l.Notifications <- PlaybackNotification{
			PlaybackEpoch: job.PlaybackEpoch,
			LoadRequestID: job.LoadRequestID,
			Event:         PlaybackLoadError,
			VideoID:       &job.VideoID,
			Error:         &detailedErr,
		}
		return
	}

	start := time.Now()

	// Start FFmpeg process
	if err := ffmpeg.Start(); err != nil {
		detailedErr := errors.New("failed to start ffmpeg: " + err.Error())
		log.Errorf("error starting ffmpeg for %s: %v", job.VideoID, detailedErr)
		sentry.CaptureException(detailedErr)
		span.Status = sentry.SpanStatusInternalError
		l.Notifications <- PlaybackNotification{
			PlaybackEpoch: job.PlaybackEpoch,
			LoadRequestID: job.LoadRequestID,
			Event:         PlaybackLoadError,
			VideoID:       &job.VideoID,
			Error:         &detailedErr,
		}
		return
	}

	// Buffer the entire audio output into memory
	type result struct {
		buf *bytes.Buffer
		err error
	}
	done := make(chan result, 1)

	go func() {
		var buf bytes.Buffer
		_, err := io.Copy(&buf, stdout)
		done <- result{&buf, err}
	}()

	// Scale timeout with video length: at least 60s, or 1/4 of the video duration,
	// capped at 30 minutes. Falls back to 3 minutes for unknown-length content.
	// The cap matters because Load() holds l.mutex for its full duration — an
	// unbounded timeout on a stalled multi-hour stream would block all subsequent
	// loads for the guild.
	loadTimeout := 3 * time.Minute
	if job.Duration > 0 {
		scaled := job.Duration / 4
		if scaled < 60*time.Second {
			scaled = 60 * time.Second
		}
		if scaled > 30*time.Minute {
			scaled = 30 * time.Minute
		}
		loadTimeout = scaled
	}
	if l.loadTimeoutOverride > 0 {
		loadTimeout = l.loadTimeoutOverride
	}

	// Wait for FFmpeg to complete, handle cancellation or timeout
	select {
	case <-l.canceled:
		l.logger.Debugf("load for %s canceled", job.VideoID)
		span.Status = sentry.SpanStatusCanceled
		if ffmpeg.Process != nil {
			ffmpeg.Process.Kill()
			ffmpeg.Wait() // Reap zombie process
		}
		// Drain the done channel to let the goroutine exit cleanly
		go func() { <-done }()
		l.Notifications <- PlaybackNotification{
			PlaybackEpoch: job.PlaybackEpoch,
			LoadRequestID: job.LoadRequestID,
			Event:         PlaybackLoadCanceled,
			VideoID:       &job.VideoID,
		}
		log.Tracef("sent load canceled event for %s", job.VideoID)
		return

	case <-ctx.Done():
		if ffmpeg.Process != nil {
			_ = ffmpeg.Process.Kill()
			_ = ffmpeg.Wait()
		}
		go func() { <-done }()
		l.Notifications <- PlaybackNotification{Event: PlaybackLoadCanceled, VideoID: &job.VideoID, PlaybackEpoch: job.PlaybackEpoch, LoadRequestID: job.LoadRequestID}
		return

	case res := <-done:
		// Check for copy errors
		if res.err != nil {
			if ffmpeg.Process != nil {
				_ = ffmpeg.Process.Kill()
				_ = ffmpeg.Wait()
			}
			errMsg := "failed to read ffmpeg output: " + res.err.Error() + ffmpegErrorClass(stderr.Bytes())
			detailedErr := errors.New(errMsg)
			log.Errorf("error loading %s: %v", job.VideoID, detailedErr)
			sentry.CaptureException(detailedErr)
			span.Status = sentry.SpanStatusInternalError
			l.Notifications <- PlaybackNotification{
				PlaybackEpoch: job.PlaybackEpoch,
				LoadRequestID: job.LoadRequestID,
				Event:         PlaybackLoadError,
				VideoID:       &job.VideoID,
				Error:         &detailedErr,
			}
			return
		}

		// Wait for FFmpeg to exit and check for errors
		if err := ffmpeg.Wait(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
			errMsg := "ffmpeg exited with error: " + err.Error()
			errMsg += ffmpegErrorClass(stderr.Bytes())
			detailedErr := errors.New(errMsg)
			log.Errorf("error loading %s: %v", job.VideoID, detailedErr)
			sentry.CaptureException(detailedErr)
			span.Status = sentry.SpanStatusInternalError
			l.Notifications <- PlaybackNotification{
				PlaybackEpoch: job.PlaybackEpoch,
				LoadRequestID: job.LoadRequestID,
				Event:         PlaybackLoadError,
				VideoID:       &job.VideoID,
				Error:         &detailedErr,
			}
			return
		}

		// Success - record buffer size and set OK status
		span.Status = sentry.SpanStatusOK
		span.SetData("buffer_bytes", res.buf.Len())
		span.SetData("load_duration_ms", time.Since(start).Milliseconds())

		log.Tracef("loaded %s (%d bytes)", job.VideoID, res.buf.Len())
		bytesLoaded := uint64(res.buf.Len())
		bytesPerSecond := uint64(48000 * 2 * 2) // sampleRate * bytesPerSample * channels
		durationNs := (bytesLoaded * 1000000000) / bytesPerSecond
		duration := time.Duration(durationNs).Round(time.Second)
		if job.StartOffset > 0 && job.Duration > 0 && (duration < job.Duration-job.StartOffset-3*time.Second || duration > job.Duration-job.StartOffset+3*time.Second) {
			detailedErr := errors.New("recovery seek could not be verified")
			l.Notifications <- PlaybackNotification{PlaybackEpoch: job.PlaybackEpoch, LoadRequestID: job.LoadRequestID, Event: PlaybackLoadError, VideoID: &job.VideoID, Error: &detailedErr}
			return
		}

		output := io.NopCloser(bytes.NewReader(res.buf.Bytes()))
		l.Notifications <- PlaybackNotification{
			PlaybackEpoch: job.PlaybackEpoch,
			LoadRequestID: job.LoadRequestID,
			Event:         PlaybackLoaded,
			VideoID:       &job.VideoID,
			LoadResult: &LoadResult{
				PlaybackEpoch: job.PlaybackEpoch,
				LoadRequestID: job.LoadRequestID,
				ffmpegOut:     output,
				VideoID:       job.VideoID,
				Title:         job.Title,
				Duration:      duration + job.StartOffset,
				StartOffset:   job.StartOffset,
			},
		}
		log.Tracef("sent loaded event for %s", job.VideoID)
		return

	case <-time.After(loadTimeout):
		if ffmpeg.Process != nil {
			_ = ffmpeg.Process.Kill()
			_ = ffmpeg.Wait() // Reap process and finish copying stderr.
		}
		errMsg := "ffmpeg timed out after " + loadTimeout.Round(time.Second).String() + ffmpegErrorClass(stderr.Bytes())
		detailedErr := errors.New(errMsg)
		log.Errorf("ffmpeg timed out for %s: %v", job.VideoID, detailedErr)
		sentry.CaptureException(detailedErr)
		span.Status = sentry.SpanStatusDeadlineExceeded
		// Drain the done channel to let the goroutine exit cleanly
		go func() { <-done }()
		l.Notifications <- PlaybackNotification{
			PlaybackEpoch: job.PlaybackEpoch,
			LoadRequestID: job.LoadRequestID,
			Event:         PlaybackLoadError,
			VideoID:       &job.VideoID,
			Error:         &detailedErr,
		}
		return
	}
}

// FFmpeg stderr can contain signed stream URLs. Keep only the classification
// needed by recovery, after Wait has finished the stderr writer.
func ffmpegErrorClass(stderr []byte) string {
	for _, category := range []struct{ match, label string }{
		{"403 Forbidden", "403 Forbidden"},
		{"Server returned 404", "HTTP 404"},
		{"404 Not Found", "HTTP 404"},
		{"Server returned 5", "HTTP 5xx"},
		{"Invalid data found when processing input", "invalid input data"},
		{"Connection timed out", "connection timeout"},
		{"Connection reset by peer", "connection reset"},
		{"moov atom not found", "incomplete MP4"},
		{"Protocol not found", "unsupported protocol"},
	} {
		if bytes.Contains(stderr, []byte(category.match)) {
			return " | " + category.label
		}
	}
	return ""
}

func (l *Loader) Cancel() {
	// Non-blocking send to the buffered(1) canceled channel. If Load() is
	// already in its select, it picks this up immediately. If Load() hasn't
	// reached the select yet (FFmpeg is still starting), the signal sits in
	// the buffer until the select fires. Load() drains any stale signal at
	// the start of each invocation to prevent a cancel from one call leaking
	// into the next.
	select {
	case l.canceled <- true:
	default:
	}
}
