package components

import "context"

type taskServerPreference struct{ ID, Name string }
type serverPreferenceKey struct{}

func WithTaskServerPreference(ctx context.Context, id, name string) context.Context {
	return context.WithValue(ctx, serverPreferenceKey{}, taskServerPreference{id, name})
}
func preferredTaskServer(ctx context.Context) taskServerPreference {
	pref, _ := ctx.Value(serverPreferenceKey{}).(taskServerPreference)
	return pref
}

func TaskServerPreference(ctx context.Context) (id, name string) {
	pref := preferredTaskServer(ctx)
	return pref.ID, pref.Name
}
