package handlers

import "testing"

func TestSyncReply(t *testing.T) {
	got := syncReply("hello")
	if got.Type != 4 {
		t.Fatalf("syncReply type = %d, want 4", got.Type)
	}
	if got.Data.Content != "hello" {
		t.Fatalf("syncReply content = %q", got.Data.Content)
	}
	if got.Data.Flags != 0 {
		t.Fatalf("syncReply flags = %d, want 0 (channel-visible)", got.Data.Flags)
	}
}

func TestEphemeralReply(t *testing.T) {
	got := ephemeralReply("nope")
	if got.Type != 4 {
		t.Fatalf("ephemeralReply type = %d, want 4", got.Type)
	}
	if got.Data.Content != "nope" {
		t.Fatalf("ephemeralReply content = %q", got.Data.Content)
	}
	if got.Data.Flags != 64 {
		t.Fatalf("ephemeralReply flags = %d, want 64 (ephemeral)", got.Data.Flags)
	}
}
