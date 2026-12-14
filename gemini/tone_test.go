package gemini

import (
	"context"
	"strings"
	"testing"
	"time"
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

func TestToneResolverIsLazyAndPropagates(t *testing.T) {
	calls := 0
	ctx := WithToneResolver(context.Background(), func(context.Context) string {
		calls++
		return "warm"
	})
	if calls != 0 {
		t.Fatalf("resolver ran before a prompt was built (calls=%d)", calls)
	}

	// The tone must propagate through child contexts (e.g. the per-command
	// timeout context) without being resolved until read.
	child, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if got := ToneFromContext(child); got != "warm" {
		t.Fatalf("ToneFromContext(child) = %q, want \"warm\"", got)
	}
	if calls != 1 {
		t.Fatalf("resolver calls = %d, want 1", calls)
	}
}

func TestToneContextDefaultIsEmpty(t *testing.T) {
	if got := ToneFromContext(context.Background()); got != "" {
		t.Fatalf("ToneFromContext(empty) = %q, want \"\"", got)
	}
	// A nil resolver and an empty constant tone must not add a value.
	if WithToneResolver(context.Background(), nil) != context.Background() {
		t.Fatal("WithToneResolver(nil) must return the same context")
	}
	if WithTone(context.Background(), "") != context.Background() {
		t.Fatal("WithTone(\"\") must return the same context")
	}
}

func TestUserPromptIncludesToneButMachinePromptDoesNot(t *testing.T) {
	ctx := WithTone(context.Background(), "dry")

	user := buildPrompt(ctx, "do the thing")
	if !strings.HasPrefix(user, PersonalityPrompt) {
		t.Fatalf("user prompt must start with the personality: %q", user)
	}
	if !strings.Contains(user, "Guild tone for this server: dry") {
		t.Fatalf("user prompt must include the tone: %q", user)
	}

	// Machine-consumed prompts (search queries, track selection) must NOT carry
	// the tone, so a styling preference cannot change what is selected.
	machine := buildMachinePrompt("select a track")
	if !strings.HasPrefix(machine, PersonalityPrompt) {
		t.Fatalf("machine prompt must start with the personality: %q", machine)
	}
	if strings.Contains(machine, "Guild tone") {
		t.Fatalf("machine prompt must not carry a tone: %q", machine)
	}
}
