package app

import (
	"errors"
	"fmt"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"

	"spotmini-gui/internal/backend"
	"spotmini-gui/internal/logging"
	"spotmini-gui/internal/playback"
)

// Refresh this far before the real expiry, so a call landing right on
// the boundary doesn't use an already-stale token.
const tokenRefreshBuffer = 60 * time.Second

// How long to leave a failed forced refresh alone before trying again.
// Long enough that a poll every ten seconds can't turn one broken token
// into a steady stream of refresh attempts, short enough that a blip
// clears on its own well within a track.
const refreshRetryCooldown = 30 * time.Second

// How long a completed sign-in stands as proof that signing in is not
// the answer. Long, because the failure it guards against is an account
// the Spotify app will not serve at all - which no amount of consent
// changes - but not permanent, so someone who fixes it at Spotify's end
// gets picked up without relaunching.
const reauthCooldown = 15 * time.Minute

// getToken returns the access token, refreshing first if it's expired.
// Checks wall-clock expiry on every call rather than trusting
// startTokenRefreshLoop: that ticker uses the monotonic clock, which
// pauses while the machine sleeps, so it under-counts real elapsed
// time and can leave the token stale after a long sleep.
func (a *App) getToken() string {
	a.tokenMu.RLock()
	token := a.accessToken
	refresh := a.refreshTok
	expires := a.tokenExpiresAt
	a.tokenMu.RUnlock()

	if refresh == "" || time.Now().Before(expires.Add(-tokenRefreshBuffer)) {
		return token
	}

	a.refresh(token, false)

	a.tokenMu.RLock()
	defer a.tokenMu.RUnlock()
	return a.accessToken
}

// errNoRefreshToken means there is nothing to refresh with.
var errNoRefreshToken = errors.New("no refresh token")

// refreshToken is backend.RefreshToken, swapped out by the tests.
var refreshToken = backend.RefreshToken

// refresh trades the refresh token for a new access token. A nil error
// means the token in play is now a good one.
//
// usedToken is the access token the caller was working with - either the
// stale one getToken found, or the one Spotify just rejected. It is what
// makes this single-flight: a caller that arrives to find the token has
// already moved on has nothing left to do, so a burst of rejected
// requests produces one refresh between them rather than one each. That
// matters beyond mere waste, because Spotify rotates the refresh token
// and invalidates the old one, so two refreshes racing with the same
// value means one of them comes back invalid_grant.
//
// reachable says the caller just had an answer from Spotify, so a refresh
// that failed for want of a connection is worth repeating right away.
// Without it, coming back online within the cooldown of the last failed
// attempt left the expired token in use, and Spotify's 401 to that was
// taken for a dead login.
//
// The network call deliberately happens with no lock held. It used to run
// under tokenMu's write lock, which meant every hotkey and every poll
// queued behind it - and with no timeout on the client, a connection that
// stalled instead of failing froze the whole app for as long as the OS
// took to give up.
func (a *App) refresh(usedToken string, reachable bool) error {
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()

	a.tokenMu.RLock()
	refreshTok := a.refreshTok
	current := a.accessToken
	failedAt := a.refreshFailedAt
	lastErr := a.refreshErr
	a.tokenMu.RUnlock()

	if refreshTok == "" {
		return errNoRefreshToken
	}
	// Someone refreshed while we waited our turn, so the token this
	// caller had trouble with isn't the one in play any more.
	if current != usedToken {
		return nil
	}
	// A refresh that just failed will not have started working seconds
	// later, and the callers here include a poll. Without this, one dead
	// refresh token means a request to Spotify's token endpoint every
	// couple of seconds for as long as the app is open.
	backOnline := reachable && errors.Is(lastErr, backend.ErrNetwork)
	if lastErr != nil && time.Since(failedAt) < refreshRetryCooldown && !backOnline {
		return lastErr
	}

	newToken, err := refreshToken(refreshTok)
	if err != nil {
		logging.Printf("Token refresh failed: %v", err)
		a.tokenMu.Lock()
		a.refreshFailedAt = time.Now()
		a.refreshErr = err
		a.tokenMu.Unlock()
		return err
	}

	a.tokenMu.Lock()
	a.accessToken = newToken.AccessToken
	if newToken.RefreshToken != "" {
		a.refreshTok = newToken.RefreshToken
	}
	a.tokenExpiresAt = newToken.ExpiresAt
	a.refreshFailedAt, a.refreshErr = time.Time{}, nil
	a.tokenMu.Unlock()

	// To the log file, not just stdout: a built app has no console, and
	// a refresh is infrequent enough to be worth a line - it's the thing
	// that goes quiet first when auth starts failing.
	logging.Printf("Access token refreshed")
	return nil
}

// replaceRejected gets a new access token after Spotify turned token
// down. Nil means there is one to try again with. ErrAuthExpired means
// the login itself is dead and only signing in helps. Anything else is
// about the moment - no connection, Spotify having trouble - and the
// login is kept: this distinction is all that stands between a dropped
// Wi-Fi and a browser tab.
func (a *App) replaceRejected(token string) error {
	err := a.refresh(token, true)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errNoRefreshToken) || errors.Is(err, backend.ErrLoginRejected):
		return playback.ErrAuthExpired
	case errors.Is(err, backend.ErrNetwork):
		return fmt.Errorf("%w: %v", playback.ErrUnreachable, err)
	}
	return fmt.Errorf("%w: %v", playback.ErrSpotifyDown, err)
}

// errNotSignedIn is what a read answers with while the launch sign-in
// is still running and there is no token to send yet.
//
// It exists because the alternative is worse than a wasted request:
// Spotify answers an empty bearer token with a 401, and a 401 is
// exactly what a credential gone bad looks like. The frontend starts
// polling the moment the page loads, seconds before a first-run login
// can possibly have finished, so that 401 used to send the poll down
// the auth-failure path - deleting the saved token and starting a
// second login flow against the one the user was already looking at.
var errNotSignedIn = errors.New("not signed in yet")

// retryOnAuthFailure runs read, and if Spotify rejected the token,
// refreshes it and runs read once more.
//
// One retry, not a loop: either the new token works or the refresh
// itself is the problem, and hammering a rejected credential is how an
// account ends up rate limited on top of everything else.
func retryOnAuthFailure[T any](a *App, read func(token string) (T, error)) (T, error) {
	token := a.getToken()
	// Empty only before the launch sign-in lands: nothing clears the
	// in-memory token afterwards, not even a re-login that fails. So
	// this is "no token yet", never "the token went away".
	if token == "" {
		var zero T
		return zero, errNotSignedIn
	}

	value, err := read(token)
	if !errors.Is(err, playback.ErrAuthExpired) {
		return value, err
	}
	if err = a.replaceRejected(token); err == nil {
		value, err = read(a.getToken())
	}
	// Either Spotify turned the refresh token down, or it rejected a
	// token minted seconds ago. The credential isn't stale, the grant
	// behind it is - which no further refreshing will change.
	if errors.Is(err, playback.ErrAuthExpired) {
		a.reauthorize()
	}
	return value, err
}

// setTokens takes the whole TokenResponse rather than its pieces so the
// expiry comes from the token itself.
//
// It used to be recomputed here as now+ExpiresIn, which is only right
// for a token minted this instant. A saved token reused at startup was
// issued at some earlier point, so that arithmetic would have dated it
// from launch and left getToken believing a nearly-dead token had a full
// hour on it.
func (a *App) setTokens(t backend.TokenResponse) {
	a.tokenMu.Lock()
	defer a.tokenMu.Unlock()
	a.accessToken = t.AccessToken
	if t.RefreshToken != "" {
		a.refreshTok = t.RefreshToken
	}
	a.tokenExpiresAt = t.ExpiresAt
	// A brand new credential is not owed the cooldown the old one
	// earned by failing - without this, a fresh sign-in still sat out
	// the backoff before anything would refresh again.
	a.refreshFailedAt, a.refreshErr = time.Time{}, nil
}

// reauthorize throws the saved token away and asks for consent again,
// because Spotify is rejecting one that refreshing cannot mend.
//
// A refresh only ever returns the same grant. So a grant Spotify has
// stopped honouring - consent withdrawn, or scopes that were never
// granted properly to begin with - survives every refresh, and
// therefore every relaunch: GetAccessTokenFull only reaches the browser
// flow when the refresh *fails*, and this one succeeds every time. The
// bar used to advise a restart for exactly this, which could not
// possibly help, and left people restarting into the same dead state
// indefinitely.
//
// Runs in the background and returns straight away. The command that
// tripped it is already lost; what matters is that the next one works.
// reauthDecision is what claimReauth decided, and why.
//
// Spelled out rather than inferred from the duration beside it: a
// sign-in that finished microseconds ago reports an elapsed time of
// exactly zero on a coarse clock, which is indistinguishable from "no
// duration applies" - and reading that as "one is already running"
// swallowed the only message the user was going to get.
type reauthDecision int

const (
	reauthClaimed reauthDecision = iota
	// Another sign-in holds the claim and will report for itself.
	reauthInFlight
	// One finished recently and requests are being rejected anyway.
	reauthOnCooldown
)

// claimReauth decides whether this caller should run the sign-in flow,
// and marks it as running if so.
//
// One completed sign-in is the whole budget. Arriving here after one
// means a token minted from fresh consent was rejected as well, and the
// next would be rejected for the same reason - an account this Spotify
// app will not serve, rather than a credential gone stale. Without the
// cooldown, the poll that fails every ten seconds opened a browser tab
// every ten seconds.
func (a *App) claimReauth() (reauthDecision, time.Duration) {
	a.reauthMu.Lock()
	defer a.reauthMu.Unlock()

	if a.reauthorizing {
		return reauthInFlight, 0
	}
	if !a.reauthorizedAt.IsZero() {
		if since := time.Since(a.reauthorizedAt); since < reauthCooldown {
			return reauthOnCooldown, since
		}
	}

	a.reauthorizing = true
	return reauthClaimed, 0
}

// claimLaunchSignIn marks the sign-in that runs at launch as the one in
// flight, so anything that finds itself without a working token while
// it runs leaves it alone instead of starting a rival flow.
//
// Unconditional, unlike claimReauth: this runs from startup, before the
// frontend has loaded and before a hotkey can fire, so there is nothing
// else that could be holding the claim yet.
func (a *App) claimLaunchSignIn() {
	a.reauthMu.Lock()
	defer a.reauthMu.Unlock()
	a.reauthorizing = true
}

// releaseSignIn hands the claim back, whatever the outcome was. Shared
// by both flows, so the launch sign-in and a mid-session re-login can
// never both believe they hold it.
func (a *App) releaseSignIn() {
	a.reauthMu.Lock()
	defer a.reauthMu.Unlock()
	a.reauthorizing = false
}

// launchSignIn resolves a token at startup - reusing the saved one,
// refreshing it, or falling back to the browser flow - and reports
// whether the app ended up with one.
//
// It holds the sign-in claim for the whole thing, browser wait
// included, which can run to minutes. That is the point rather than a
// side effect: everything else that finds a token Spotify won't accept
// asks reauthorize to replace it, and while this is running a
// replacement is already on its way.
func (a *App) launchSignIn() bool {
	defer a.releaseSignIn()

	token, err := backend.GetAccessTokenFull()
	if err != nil {
		// Nothing here can recover: there's no token, so every
		// playback call would fail, and the login flow has already
		// ended. Saying so in the bar is the whole point - the app
		// otherwise sits on "Loading..." forever, looking hung.
		logging.Printf("Login failed: %v", err)
		runtime.EventsEmit(a.ctx, "login-failed")
		return false
	}

	// Stored before the deferred release, so there is never an instant
	// where the claim is free and the token is still empty - which is
	// the exact state a poll turns into a second login.
	a.setTokens(token)
	runtime.EventsEmit(a.ctx, "logged-in")
	return true
}

func (a *App) reauthorize() {
	// Every part of this is user-facing - it opens a browser, deletes a
	// credential and talks to the bar - so without a live window there
	// is nobody to sign in and nothing to tell. Guards the unit tests
	// too, which reach the auth-failure path with no ctx and would
	// otherwise delete the developer's own token and open a tab.
	if a.ctx == nil {
		return
	}

	switch decision, since := a.claimReauth(); decision {
	case reauthInFlight:
		// The one already running will report whatever it finds.
		return
	case reauthOnCooldown:
		logging.Printf("Spotify still rejecting requests %s after a fresh sign-in - not asking again", since.Round(time.Millisecond))
		runtime.EventsEmit(a.ctx, "command-failed", "Spotify keeps refusing this account")
		return
	}

	go func() {
		defer a.releaseSignIn()

		logging.Printf("Spotify rejected the login - asking for consent again")

		// Removed before the flow starts, so a login the user abandons
		// doesn't leave the dead credential behind to be picked up and
		// trusted on the next launch.
		if err := backend.ForgetToken(); err != nil {
			logging.Printf("Could not delete the saved token: %v", err)
		}
		runtime.EventsEmit(a.ctx, "signing-in")

		token, err := backend.Login()
		if err != nil {
			logging.Printf("Signing in again failed: %v", err)
			runtime.EventsEmit(a.ctx, "login-failed")
			return
		}

		a.setTokens(token)
		// Stamped on success only. A flow that failed or was abandoned
		// proved nothing about the account, so it shouldn't spend the
		// one attempt - but a completed one did, and anything still
		// being rejected after it is not a sign-in problem.
		a.reauthMu.Lock()
		a.reauthorizedAt = time.Now()
		a.reauthMu.Unlock()

		logging.Printf("Signed in again")
		runtime.EventsEmit(a.ctx, "logged-in")
	}()
}

// startTokenRefreshLoop refreshes every 50 minutes so calls rarely
// stall on a refresh. Just an optimisation - getToken's expiry check
// is what actually guarantees a valid token.
func (a *App) startTokenRefreshLoop() {
	ticker := time.NewTicker(50 * time.Minute)
	defer ticker.Stop()

	for range ticker.C {
		// Through refresh() like everything else, so a tick that lands
		// while a command is already refreshing doesn't spend the same
		// rotating refresh token a second time.
		a.refresh(a.currentAccessToken(), false)
	}
}

// currentAccessToken reads the token without the expiry check getToken
// does - only the refresh paths want this, to say which token they were
// working from.
func (a *App) currentAccessToken() string {
	a.tokenMu.RLock()
	defer a.tokenMu.RUnlock()
	return a.accessToken
}
