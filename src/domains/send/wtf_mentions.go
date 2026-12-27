package send

import "context"

type mentionsOffKey struct{}

// WithoutMentions marks a send that must not mention anyone, even where its
// text holds "@27825550123" (WTF: one-number API keys). The text is not changed.
func WithoutMentions(ctx context.Context) context.Context {
	return context.WithValue(ctx, mentionsOffKey{}, true)
}

func MentionsOff(ctx context.Context) bool {
	off, _ := ctx.Value(mentionsOffKey{}).(bool)
	return off
}
