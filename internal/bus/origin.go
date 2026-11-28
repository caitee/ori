package bus

import "context"

// Origin identifies the conversation that authorized a tool invocation.
type Origin struct{ Channel, ChatID, SessionKey, SenderID string }
type originKey struct{}

// WithOrigin carries trusted routing details into tool and child-agent calls.
func WithOrigin(ctx context.Context, origin Origin) context.Context {
	return context.WithValue(ctx, originKey{}, origin)
}

// OriginFrom returns the current conversation route.
func OriginFrom(ctx context.Context) (Origin, bool) {
	origin, ok := ctx.Value(originKey{}).(Origin)
	return origin, ok
}
