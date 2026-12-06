// Package diagnostics stores a small, bounded journal of safe incident events.
package diagnostics

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

type Event string

const (
	VoiceUnready            Event = "voice_unready"
	RecoveryAttempt         Event = "recovery_attempt"
	RecoverySucceeded       Event = "recovery_succeeded"
	RecoveryFailed          Event = "recovery_failed"
	StreamResolutionOK      Event = "stream_resolution_ok"
	StreamResolutionTimeout Event = "stream_resolution_timeout"
	StreamResolutionBusy    Event = "stream_resolution_busy"
	StreamResolutionFailed  Event = "stream_resolution_failed"

	// Frame send failures with reason categorization (audio/player.go call sites)
	FrameSendFailureNormal     Event = "frame_send_failure:normal"      // Sending regular song frames
	FrameSendFailureFade       Event = "frame_send_failure:fade"        // Sending fade-out frames
	FrameSendFailurePauseDrain Event = "frame_send_failure:pause_drain" // Waiting for pause fade to drain
	FrameSendFailureTransition Event = "frame_send_failure:transition"  // Sending transition/announcement frames
	FrameSendFailureCompletion Event = "frame_send_failure:completion"  // Waiting for final frames to drain
)

const maxFileBytes int64 = 1 << 20
const archiveCount = 3

type Journal struct {
	mu      sync.Mutex
	path    string
	queue   chan entry
	dropped atomic.Uint64
	failed  atomic.Uint64
}

type entry struct {
	Time    time.Time `json:"time"`
	Event   Event     `json:"event"`
	Attempt int       `json:"attempt,omitempty"`
	Guild   uint64    `json:"guild,omitempty"`
}

// Default is configured once at startup, before playback goroutines run.
var Default *Journal

// RecordAsync keeps slow storage off the voice lifecycle. An event still in
// flight at process termination may be lost.
func RecordAsync(event Event, attempt int, guild uint64) {
	j := Default
	if j == nil {
		return
	}
	select {
	case j.queue <- entry{Time: time.Now().UTC(), Event: event, Attempt: attempt, Guild: guild}:
	default:
		j.dropped.Add(1)
	}
}

func New(dir string) *Journal {
	j := &Journal{path: filepath.Join(dir, "incident-events.jsonl"), queue: make(chan entry, 64)}
	go func() {
		var reported uint64
		for e := range j.queue {
			if dropped := j.dropped.Load(); dropped != reported {
				log.Print("incident journal queue full; events dropped")
				reported = dropped
			}
			if err := j.record(e); err != nil {
				j.failed.Add(1)
				log.Print("incident journal write failed")
			}
		}
	}()
	return j
}

// Record accepts fixed event names and numeric metadata only. Sync makes a
// best effort to survive a process or host crash; storage can still fail.
func (j *Journal) Record(event Event, attempt int) error {
	return j.record(entry{Time: time.Now().UTC(), Event: event, Attempt: attempt})
}

func (j *Journal) record(e entry) error {
	switch e.Event {
	case VoiceUnready, RecoveryAttempt, RecoverySucceeded, RecoveryFailed,
		StreamResolutionOK, StreamResolutionTimeout, StreamResolutionBusy, StreamResolutionFailed,
		FrameSendFailureNormal, FrameSendFailureFade, FrameSendFailurePauseDrain,
		FrameSendFailureTransition, FrameSendFailureCompletion:
	default:
		return errors.New("unknown diagnostic event")
	}
	// Attempt field encodes multiple schemas:
	// - Recovery attempts: 0-100 (bounded retry count)
	// - Frame send metrics: (depth << 8) | capacity (up to 65535 for encoded metrics)
	// Allow full uint16 range to support both use cases.
	if e.Attempt < 0 || e.Attempt > 65535 {
		return errors.New("invalid attempt")
	}
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(j.path), 0700); err != nil {
		return err
	}
	info, err := os.Stat(j.path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	created := os.IsNotExist(err)
	previousSize := int64(0)
	if !created {
		previousSize = info.Size()
		previousSize, err = repairTail(j.path, previousSize)
		if err != nil {
			return err
		}
	}
	if !created && previousSize+int64(len(data)) > maxFileBytes {
		for i := archiveCount; i >= 1; i-- {
			old := j.path
			if i > 1 {
				old = j.path + "." + string(rune('0'+i-1))
			}
			newPath := j.path + "." + string(rune('0'+i))
			if err := os.Rename(old, newPath); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		dir, err := os.Open(filepath.Dir(j.path))
		if err != nil {
			return err
		}
		err = dir.Sync()
		if closeErr := dir.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		created = true
		previousSize = 0
	}
	f, err := os.OpenFile(j.path, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if created {
		dir, openErr := os.Open(filepath.Dir(j.path))
		if openErr != nil {
			_ = f.Close()
			return openErr
		}
		syncErr := dir.Sync()
		if closeErr := dir.Close(); syncErr == nil {
			syncErr = closeErr
		}
		if syncErr != nil {
			_ = f.Close()
			return syncErr
		}
	}
	if previousSize > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, previousSize-1); err != nil {
			_ = f.Close()
			return err
		}
		if last[0] != '\n' {
			content := make([]byte, previousSize)
			if _, err := f.ReadAt(content, 0); err != nil {
				_ = f.Close()
				return err
			}
			previousSize = int64(bytes.LastIndexByte(content, '\n') + 1)
			if err := f.Truncate(previousSize); err != nil {
				_ = f.Close()
				return err
			}
		}
	}
	n, err := f.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		if truncateErr := f.Truncate(previousSize); truncateErr != nil {
			err = errors.Join(err, truncateErr)
		}
		if syncErr := f.Sync(); syncErr != nil {
			err = errors.Join(err, syncErr)
		}
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// Repair a crash-interrupted final record before either appending or rotating.
func repairTail(path string, size int64) (int64, error) {
	if size == 0 {
		return 0, nil
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	last := make([]byte, 1)
	if _, err := f.ReadAt(last, size-1); err != nil {
		return 0, err
	}
	if last[0] == '\n' {
		return size, nil
	}
	length := size
	if length > maxFileBytes {
		length = maxFileBytes
	}
	buf := make([]byte, length)
	if _, err := f.ReadAt(buf, size-length); err != nil {
		return 0, err
	}
	pos := bytes.LastIndexByte(buf, '\n')
	newSize := int64(0)
	if pos >= 0 {
		newSize = size - length + int64(pos) + 1
	}
	if err := f.Truncate(newSize); err != nil {
		return 0, err
	}
	if err := f.Sync(); err != nil {
		return 0, err
	}
	return newSize, nil
}
