package gemini

import "context"

// toneContextKey is the context key under which a guild's free-text tone is
// carried into Gemini prompt construction.
type toneContextKey struct{}

// WithToneResolver returns a context carrying a lazy tone resolver. The resolver
// is invoked only when a prompt is actually built, so commands that never
// generate text perform no tone lookup at all (e.g. /ping). The resolver
// receives the building context, so its lookup can honor the caller's deadline.
// A nil resolver returns the context unchanged.
func WithToneResolver(ctx context.Context, resolve func(context.Context) string) context.Context {
	if resolve == nil || ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, toneContextKey{}, resolve)
}

// WithTone returns a context carrying a constant tone. An empty tone returns the
// context unchanged, so callers can apply it unconditionally.
func WithTone(ctx context.Context, tone string) context.Context {
	if tone == "" {
		return ctx
	}
	return WithToneResolver(ctx, func(context.Context) string { return tone })
}

// ToneFromContext resolves the guild tone carried by ctx, or "" when none is
// set. Resolution is lazy: it runs the resolver supplied by WithToneResolver,
// passing ctx so the lookup can honor its deadline.
func ToneFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	resolve, ok := ctx.Value(toneContextKey{}).(func(context.Context) string)
	if !ok {
		return ""
	}
	return resolve(ctx)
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
