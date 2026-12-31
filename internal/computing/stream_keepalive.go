package computing

import (
	"context"
	"sync/atomic"
	"time"
)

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

// hasStreamKeepalive reports whether ctx carries a keepalive to call.
func hasStreamKeepalive(ctx context.Context) bool {
	f, ok := ctx.Value(streamKeepaliveKey{}).(func())
	return ok && f != nil
}

// streamIdleKeepaliveAfter is how long a backend that has answered may send
// nothing before the node looks at whether it is still generating.
var streamIdleKeepaliveAfter = streamKeepaliveInterval

// keepaliveWhileIdle looks at the backend once per interval for as long as it
// has sent nothing for at least that long, calls keepalive each time working
// reports that the engine is generating, and returns a function that stops it.
// lastData holds the UnixNano time of the backend's last line.
//
// A backend that buffers a tool call until it is complete sends no chunk and
// no SSE comment while it writes the arguments, which for a large file is
// longer than the hub's inactivity window. An open connection alone is not
// evidence of work, so the node vouches for the stream only on what the
// engine's own counters show: see backendActivity. reset is called on a tick
// that finds data flowing, so that the next silence starts from a fresh
// reading. The caller's idle limit still ends a stream whose backend has
// stopped.
func keepaliveWhileIdle(ctx context.Context, interval time.Duration, lastData *atomic.Int64, working func() bool, reset func(), keepalive func()) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, lastData.Load())) < interval {
					reset()
					continue
				}
				if working() {
					keepalive()
				}
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}
