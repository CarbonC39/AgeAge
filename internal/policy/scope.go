package policy

import "context"

type CallerScope struct {
	RoomID, ThreadID, OwnerID, SessionID, RunID string
	Admin, Unattended                           bool
}
type callerScopeKey struct{}

func WithCallerScope(ctx context.Context, scope CallerScope) context.Context {
	return context.WithValue(ctx, callerScopeKey{}, scope)
}
func CallerScopeFromContext(ctx context.Context) (CallerScope, bool) {
	scope, ok := ctx.Value(callerScopeKey{}).(CallerScope)
	return scope, ok
}

type scheduledRunKey struct{}

func WithScheduledRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, scheduledRunKey{}, true)
}
func InScheduledRun(ctx context.Context) bool {
	marked, _ := ctx.Value(scheduledRunKey{}).(bool)
	return marked
}
