# Playback & Reconnect Diagnostics

This package provides structured, read-only diagnostics for playback state and voice recovery/reconnection metrics. All data is safe, non-secret metadata intended for debugging and monitoring.

## Overview

### Safe Data Only

All captured diagnostics contain only safe metadata:
- **Playback state**: boolean flags (`IsPlaying`, `IsPaused`), video IDs, song titles, queue length, epoch numbers
- **Reconnection state**: boolean flags, attempt counters, generation numbers
- **Stream resolution**: attempt counters, failure classification (timeout/busy/other)

No URLs, tokens, secrets, connection details, or production service data are captured.

### Three Diagnostic Types

#### 1. PlaybackDiagnostics

Snapshot of current playback state.

```go
type PlaybackDiagnostics struct {
    Timestamp     time.Time  // When this snapshot was captured
    GuildID       uint64     // Discord guild ID
    IsPlaying     bool       // Currently playing audio
    IsPaused      bool       // Playback paused (possible while still connected)
    CurrentVideo  string     // YouTube video ID (safe, no URL)
    CurrentTitle  string     // Track title
    QueueLength   int        // Count of queued tracks
    PlaybackEpoch uint64     // Epoch for correlation across spans
}
```

Useful for answering: "What's playing right now? Is it stuck?"

#### 2. ReconnectDiagnostics

Snapshot of voice connection recovery state.

```go
type ReconnectDiagnostics struct {
    Timestamp              time.Time  // Snapshot time
    GuildID                uint64
    VoiceConnected         bool       // Voice connection established
    VoiceRecoveryEnabled   bool       // Recovery mechanism is armed
    RecoveryActive         bool       // Currently attempting recovery
    Recovering             bool       // Playback epoch has been invalidated
    ReconnectAttempts      int        // Current attempt count
    MaxReconnectAttempts   int        // Ceiling for retries
    AttemptsExhausted      bool       // `ReconnectAttempts >= MaxReconnectAttempts`
    LifecycleGeneration    uint64     // Generation for correlation
}
```

Useful for answering: "Is voice recovery active? How many retries remain?"

#### 3. StreamResolutionMetrics

Aggregate metrics for stream URL resolution attempts.

```go
type StreamResolutionMetrics struct {
    Timestamp         time.Time  // Last update
    GuildID           uint64
    TotalAttempts     int        // All attempts, success and failure
    SuccessCount      int        // Successful resolutions
    TimeoutCount      int        // Timeout failures
    BusyRetries       int        // ErrStreamBusy retries
    OtherFailures     int        // Other categorized failures
    LastAttemptTime   time.Time  // When last attempt occurred
    LastAttemptOK     bool       // Success/failure of last attempt
    LastFailureClass  string     // "timeout" | "busy" | "other" | "" (success)
}
```

Useful for answering: "Are stream resolutions failing? Pattern?"

## Usage

### Capturing Snapshots

Three integration functions capture snapshots from controller state:

```go
import "beatbot/diagnostics"

// Playback snapshot
snap := diagnostics.CapturePlaybackSnapshot(
    guildID,                    // uint64
    isPlaying, isPaused,        // bool
    currentVideoID, currentTitle, // string
    queueLength,                // int
    playbackEpoch,              // uint64
)
diagnostics.Collector.RecordPlayback(snap)

// Reconnect snapshot
snap := diagnostics.CaptureReconnectSnapshot(
    guildID,
    voiceConnected, recoveryEnabled, recoveryActive, recovering, // bool
    attemptCount, maxAttempts,  // int
    lifecycleGeneration,        // uint64
)
diagnostics.Collector.RecordReconnect(snap)
```

### Recording Stream Resolution Outcomes

Track individual stream resolution attempts:

```go
// Record outcome of a single attempt
diagnostics.RecordStreamResolutionAttempt(guildID, succeeded, failureClass)
// failureClass: "", "timeout", "busy", or "other"

// Or capture full metrics at once
diagnostics.RecordStreamResolutionMetrics(guildID, totalAttempts, successCount, 
    timeoutCount, busyRetries, otherFailures, lastOK, lastFailureClass)
```

### Reading Diagnostics

```go
// Playback history (last N snapshots)
history := diagnostics.Collector.PlaybackHistory()
for _, snap := range history {
    fmt.Printf("At %s: playing=%v, epoch=%d\n", snap.Timestamp, snap.IsPlaying, snap.PlaybackEpoch)
}

// Reconnect history
history := diagnostics.Collector.ReconnectHistory()

// Stream metrics for a guild
m := diagnostics.Collector.StreamMetrics(guildID)
if m != nil && !m.LastAttemptOK {
    fmt.Printf("Last resolution failed: %s\n", m.LastFailureClass)
}

// All stream metrics
allMetrics := diagnostics.Collector.AllStreamMetrics()
for guildID, m := range allMetrics {
    fmt.Printf("Guild %d: %d/%d successful\n", guildID, m.SuccessCount, m.TotalAttempts)
}
```

## Thread Safety

- `DiagnosticsCollector` is fully thread-safe; all public methods use internal locks.
- Returned snapshots (from `PlaybackHistory()`, `ReconnectHistory()`, `StreamMetrics()`) are immutable copies.
- Safe to call from goroutines concurrent with playback and voice recovery logic.

## Bounded Memory

- History is kept in bounded ring buffers (default: 100 entries each type).
- When capacity is reached, oldest entries are discarded.
- Create a custom collector with `NewDiagnosticsCollector(maxSize)` for different capacity.
- Global `Collector` instance is initialized once at package init.

## Safety Guarantees

✓ No URL/token/secret exposure  
✓ No external service access  
✓ No production resource mutation  
✓ No timing-sensitive measurements that could reveal internals  
✓ All fields are immutable after snapshot creation  

## Integration Points

Diagnostics should be recorded at these points in controller logic:

1. **After playback state changes**: Play, pause, skip, stop, queue update
2. **On voice connection events**: Connected, disconnected, recovery initiated/completed
3. **On stream resolution attempt**: Success or specific failure class
4. **Periodic snapshots** (optional): Low-frequency background goroutine to track stable state

## Testing

Run tests:
```bash
go test ./diagnostics -v
```

Tests cover:
- Snapshot capture correctness
- Bounded ring buffer behavior
- Thread-safe concurrent access
- Immutability of returned data
- Stream resolution attempt tracking
