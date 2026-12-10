package tool

import "context"

type callIDKey struct{}

// WithCallID returns ctx carrying the id of the tool call it runs — the
// model's tool_use id — so a tool can match the call it is executing to state
// a pipeline hook recorded for that same call.
func WithCallID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, callIDKey{}, id)
}

// CallIDFrom returns the tool call id ctx carries, or "".
func CallIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(callIDKey{}).(string)
	return id
}
