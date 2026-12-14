package gemini

import "context"

// toneContextKey is the context key under which a guild's free-text tone is
// carried into Gemini prompt construction.
type toneContextKey struct{}

// WithTone returns a context carrying the guild's free-text tone. An empty tone
// returns the context unchanged, so callers can apply it unconditionally.
func WithTone(ctx context.Context, tone string) context.Context {
	if tone == "" || ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, toneContextKey{}, tone)
}

// ToneFromContext returns the guild tone carried by ctx, or "" when none is set.
func ToneFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	tone, _ := ctx.Value(toneContextKey{}).(string)
	return tone
}

// PersonalityFor returns the shared personality prompt, extended with the guild
// tone when one is set. An empty tone returns PersonalityPrompt unchanged, so
// the default behaviour is preserved for guilds that never set a tone.
func PersonalityFor(tone string) string {
	if tone == "" {
		return PersonalityPrompt
	}
	return PersonalityPrompt + "\n\nGuild tone for this server: " + tone
}
