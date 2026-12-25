package playback

import (
	"strconv"
	"sync"
	"time"
)

const (
	rateLimitMinWait = 30 * time.Second
	// The longest polling stays off, whatever Spotify asks for: one request
	// every five minutes is no load, and it notices a limit that ended
	// early.
	rateLimitMaxWait = 5 * time.Minute
)

// rateGate says how long to leave Spotify alone after a 429. The bar once
// polled into a limit every four seconds for an hour and was refused
// every time.
type rateGate struct {
	mu    sync.Mutex
	until time.Time
	wait  time.Duration
}

var pollGate rateGate

// PollingPaused reports whether a recent 429 means the bar's timed reads
// should be skipped. Only those: a command is somebody pressing a key, and
// is worth sending regardless - and if it gets an answer, polling resumes.
func PollingPaused() bool {
	return pollGate.closed()
}

func (g *rateGate) closed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return time.Now().Before(g.until)
}

// close shuts the gate and returns for how long: what Spotify's
// Retry-After header asks for, or without one, twice as long as last time.
func (g *rateGate) close(retryAfter string) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if seconds, err := strconv.Atoi(retryAfter); err == nil && seconds > 0 {
		// Compared before multiplying, so a silly value can't overflow.
		g.wait = rateLimitMaxWait
		if seconds < int(rateLimitMaxWait/time.Second) {
			g.wait = time.Duration(seconds) * time.Second
		}
	} else {
		g.wait = min(max(2*g.wait, rateLimitMinWait), rateLimitMaxWait)
	}
	g.until = time.Now().Add(g.wait)
	return g.wait
}

// open is called on every read that worked.
func (g *rateGate) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.until, g.wait = time.Time{}, 0
}
