// Package announcementcadence provides session-local transition counting.
// It is not wired to playback or announcement settings.
package announcementcadence

// Transition identifies one logical transition within a session. Sequence must
// increase for each new transition; repeated generation attempts reuse it.
// Epoch must increase when earlier work is invalidated.
type Transition struct {
	Epoch    uint64
	Sequence uint64
}

// Counter is owned by a single serialized caller. Its zero value starts a new
// session. It retains only the latest committed identity, not song metadata.
type Counter struct {
	last  Transition
	count uint64
}

// Preview returns the occasional-mode decision for an identity without
// consuming a count. Validity is relative only to the last committed identity;
// the caller must check live ownership and generation under its own fence. A
// preview is provisional and may change if another transition commits first.
// The first, fourth, seventh, ... committed transitions
// are selected. A superseded identity cannot be previewed as current.
func (c *Counter) Preview(id Transition) (selected, valid bool) {
	if id.Epoch == 0 || id.Sequence == 0 || id.Epoch < c.last.Epoch ||
		(id.Epoch == c.last.Epoch && id.Sequence < c.last.Sequence) {
		return false, false
	}
	if id == c.last {
		return (c.count-1)%3 == 0, true
	}
	return c.count%3 == 0, true
}

// Commit advances once for a new identity. The caller must fence stale work
// and call this only when the logical transition actually occurs; Preview does
// not reserve or validate playback ownership. Repeated commits are idempotent.
func (c *Counter) Commit(id Transition) (selected, valid bool) {
	selected, valid = c.Preview(id)
	if !valid || id == c.last {
		return selected, valid
	}
	c.last = id
	c.count++
	return selected, true
}
