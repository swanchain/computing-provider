package computing

import "context"

type streamKeepaliveKey struct{}

// withStreamKeepalive attaches the function a stream calls when its backend
// shows signs of life without producing a chunk. Only hub requests carry one;
// the local gateway's client reads the backend's comments directly.
func withStreamKeepalive(ctx context.Context, f func()) context.Context {
	return context.WithValue(ctx, streamKeepaliveKey{}, f)
}

// streamKeepaliveFrom returns the context's keepalive, or a no-op.
func streamKeepaliveFrom(ctx context.Context) func() {
	if f, ok := ctx.Value(streamKeepaliveKey{}).(func()); ok && f != nil {
		return f
	}
	return func() {}
}
