package modelconfig

import "context"

type requestRecorderKey struct{}

// WithRequestRecorder attaches a task-scoped journal to the outbound request path.
// The recorder receives only the encoded request body, never HTTP credentials.
func WithRequestRecorder(ctx context.Context, record func(context.Context, string, []byte) error) context.Context {
	return context.WithValue(ctx, requestRecorderKey{}, record)
}
func RecordRequest(ctx context.Context, purpose string, body []byte) error {
	record, _ := ctx.Value(requestRecorderKey{}).(func(context.Context, string, []byte) error)
	if record == nil {
		return nil
	}
	return record(ctx, purpose, body)
}
