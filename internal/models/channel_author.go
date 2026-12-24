package models

import "context"

// A provider's display name is presentation metadata, never an identity for access checks.
type channelAuthorKey struct{ source, userID string }

func WithChannelSenderName(ctx context.Context, source, name string) context.Context {
	p, ok := PrincipalFromContext(ctx)
	if !ok || p.UserID == "" {
		return ctx
	}
	return context.WithValue(ctx, channelAuthorKey{source, p.UserID}, name)
}

func ChannelSenderName(ctx context.Context, source, userID string) (string, bool) {
	name, ok := ctx.Value(channelAuthorKey{source, userID}).(string)
	return name, ok
}
