// Package diagnostics provides integration helpers for recording durable incident events.
package diagnostics

// RecordFrameSendFailure records a frame send failure to the durable journal.
// Safe to call from playback loop goroutines; uses async buffered channel (capacity 64).
//
// Parameters:
//   - guildID: numeric guild identifier (zero if unknown)
//   - reason: safe categorization of which send path failed (from audio/player.go call sites):
//     "normal" (regular frames), "fade" (fade-out), "pause_drain" (pause wait),
//     "transition" (announcement/transition), "completion" (final drain)
//   - channelDepth: len(vc.OpusSend) if known and valid; pass 0 if unavailable
//   - channelCapacity: cap(vc.OpusSend) if known and valid; pass 0 if unavailable
//
// Never exposes URLs, secrets, or raw error details. Only reason category and safe numeric depth/capacity.
func RecordFrameSendFailure(guildID uint64, reason string, channelDepth, channelCapacity int) {
	if Default == nil {
		return
	}

	var event Event

	// Map reason strings to safe event types; unknown reasons default to "normal" category
	switch reason {
	case "normal":
		event = FrameSendFailureNormal
	case "fade":
		event = FrameSendFailureFade
	case "pause_drain":
		event = FrameSendFailurePauseDrain
	case "transition":
		event = FrameSendFailureTransition
	case "completion":
		event = FrameSendFailureCompletion
	default:
		event = FrameSendFailureNormal // safe fallback
	}

	// Use attempt field to encode safe numeric diagnostics:
	// attempt = (channelDepth << 8) | (min(channelCapacity, 255))
	// Allows up to 256 depth levels and 255 capacity levels without exposing raw values.
	// When both are 0 (unavailable), attempt stays 0.
	attempt := 0
	if channelDepth > 0 || channelCapacity > 0 {
		depth := channelDepth
		if depth > 255 {
			depth = 255 // cap at 8 bits
		}
		capacity := channelCapacity
		if capacity > 255 {
			capacity = 255
		}
		attempt = (depth << 8) | capacity
	}

	RecordAsync(event, attempt, guildID)
}
