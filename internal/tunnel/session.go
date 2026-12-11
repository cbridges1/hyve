package tunnel

import (
	"context"
	"net/http"
	"time"
)

// SessionCheckInterval is how often a long-lived request (a watch, exec,
// port-forward, the kubectl shell's terminal) checks its session is still
// good. With the session cache, a revoked session or a disabled user ends
// such a request within about a minute.
var SessionCheckInterval = 15 * time.Second

// WhileSignedIn returns r with a context that's canceled once valid says
// the session it came with is no longer good, so a revoked session doesn't
// keep a stream open. Canceling the context closes an upgraded connection
// too: httputil.ReverseProxy closes the backend when it's done. Call stop
// when the request is over.
func WhileSignedIn(r *http.Request, valid func(context.Context) bool) (_ *http.Request, stop func()) {
	ctx, cancel := context.WithCancel(r.Context())
	// Read here, not in the goroutine, which can outlive the request.
	interval := SessionCheckInterval
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !valid(ctx) {
					cancel()
					return
				}
			}
		}
	}()
	return r.WithContext(ctx), cancel
}
