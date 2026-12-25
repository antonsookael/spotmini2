package playback

import (
	"testing"
	"time"
)

func TestRateGateWaits(t *testing.T) {
	var g rateGate
	steps := []struct {
		retryAfter string
		want       time.Duration
	}{
		{"", 30 * time.Second},
		{"", time.Minute},
		{"7", 7 * time.Second},
		{"86400", rateLimitMaxWait},
		{"", rateLimitMaxWait},
	}
	for _, s := range steps {
		if got := g.close(s.retryAfter); got != s.want {
			t.Errorf("Retry-After %q: waits %s, want %s", s.retryAfter, got, s.want)
		}
	}
	if !g.closed() {
		t.Error("gate open right after a 429")
	}
	g.open()
	if g.closed() {
		t.Error("gate still closed after a read that worked")
	}
	if got := g.close(""); got != rateLimitMinWait {
		t.Errorf("after a read that worked the wait starts at %s, want %s", got, rateLimitMinWait)
	}
}
