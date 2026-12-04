package tunnel

import (
	"context"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A request's context ends once its session stops being valid.
func TestWhileSignedIn(t *testing.T) {
	saved := SessionCheckInterval
	SessionCheckInterval = 5 * time.Millisecond
	defer func() { SessionCheckInterval = saved }()

	var valid atomic.Bool
	valid.Store(true)
	r, stop := WhileSignedIn(httptest.NewRequest("GET", "/watch", nil), func(context.Context) bool { return valid.Load() })
	defer stop()
	select {
	case <-r.Context().Done():
		t.Fatal("ended while the session was good")
	case <-time.After(30 * time.Millisecond):
	}
	valid.Store(false)
	select {
	case <-r.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("still open after the session ended")
	}
}
