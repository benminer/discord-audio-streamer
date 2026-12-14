package gemini

import (
	"context"
	"strings"
	"testing"
)

func TestPersonalityFor(t *testing.T) {
	if got := PersonalityFor(""); got != PersonalityPrompt {
		t.Fatalf("PersonalityFor(\"\") = %q, want the default PersonalityPrompt", got)
	}
	got := PersonalityFor("dry and understated")
	if !strings.Contains(got, PersonalityPrompt) {
		t.Fatalf("PersonalityFor must retain the shared personality: %q", got)
	}
	if !strings.Contains(got, "dry and understated") {
		t.Fatalf("PersonalityFor must include the tone: %q", got)
	}
}

func TestToneContextRoundTrip(t *testing.T) {
	if got := ToneFromContext(context.Background()); got != "" {
		t.Fatalf("ToneFromContext(empty) = %q, want \"\"", got)
	}
	ctx := WithTone(context.Background(), "warm")
	if got := ToneFromContext(ctx); got != "warm" {
		t.Fatalf("ToneFromContext = %q, want \"warm\"", got)
	}
	// An empty tone must not add a value (default behaviour preserved).
	if WithTone(context.Background(), "") != context.Background() {
		t.Fatal("WithTone with empty tone must return the same context")
	}
}

func TestBuildPromptIncludesTone(t *testing.T) {
	base := buildPrompt(context.Background(), "do the thing")
	if !strings.HasPrefix(base, PersonalityPrompt) {
		t.Fatalf("base prompt must start with the personality: %q", base)
	}
	if strings.Contains(base, "Guild tone") {
		t.Fatalf("base prompt must not mention a guild tone: %q", base)
	}

	toned := buildPrompt(WithTone(context.Background(), "dry"), "do the thing")
	if !strings.Contains(toned, "Guild tone for this server: dry") {
		t.Fatalf("toned prompt = %q", toned)
	}
}
