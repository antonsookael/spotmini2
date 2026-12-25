package app

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"spotmini-gui/internal/backend"
	"spotmini-gui/internal/playback"
)

// With no refresh token there is nothing to refresh with, so a rejected
// request has to come straight back rather than being retried. Retrying
// a credential Spotify just refused is how an account earns a rate limit
// on top of the problem it already has.
func TestRetryOnAuthFailureDoesNotRetryWithoutARefreshToken(t *testing.T) {
	// Signed in, but with no refresh token behind it - an access token
	// is needed for the read to be attempted at all.
	a := &App{accessToken: "signed-in"}
	calls := 0

	_, err := retryOnAuthFailure(a, func(string) (int, error) {
		calls++
		return 0, playback.ErrAuthExpired
	})

	if calls != 1 {
		t.Errorf("read ran %d times, want 1", calls)
	}
	if !errors.Is(err, playback.ErrAuthExpired) {
		t.Errorf("err = %v, want ErrAuthExpired passed through", err)
	}
}

// Anything that isn't an auth rejection must not trigger a refresh or a
// second attempt - a rate limit retried immediately is the worst case.
func TestRetryOnAuthFailureLeavesOtherErrorsAlone(t *testing.T) {
	a := &App{accessToken: "signed-in"}

	for _, err := range []error{playback.ErrRateLimited, playback.ErrNoActiveDevice, playback.ErrUnreachable} {
		calls := 0
		_, got := retryOnAuthFailure(a, func(string) (int, error) {
			calls++
			return 0, err
		})
		if calls != 1 {
			t.Errorf("%v: read ran %d times, want 1", err, calls)
		}
		if !errors.Is(got, err) {
			t.Errorf("got %v, want %v", got, err)
		}
	}
}

// The happy path must not disturb the value it is passing through.
func TestRetryOnAuthFailureReturnsTheValue(t *testing.T) {
	a := &App{accessToken: "signed-in"}
	got, err := retryOnAuthFailure(a, func(string) (int, error) { return 42, nil })
	if err != nil || got != 42 {
		t.Errorf("got (%d, %v), want (42, nil)", got, err)
	}
}

// A read before the launch sign-in has produced a token must not reach
// Spotify at all. The request would go out with an empty bearer token,
// and the 401 it earns is indistinguishable from a credential that has
// gone bad - which is what sent the poll into reauthorize two seconds
// into a first run, deleting the saved token and opening a second
// consent tab over the one already on screen.
func TestReadsWaitForTheFirstTokenInsteadOfAsking(t *testing.T) {
	a := &App{}
	called := false

	_, err := retryOnAuthFailure(a, func(string) (int, error) {
		called = true
		return 0, nil
	})

	if called {
		t.Error("read was sent to Spotify with no token to send")
	}
	if !errors.Is(err, errNotSignedIn) {
		t.Errorf("err = %v, want errNotSignedIn", err)
	}
}

// A refresh that just failed must not be retried on the next request.
// The idle poll runs every couple of seconds, so without the cooldown
// one broken refresh token becomes a permanent stream of them.
func TestRefreshBacksOffAfterAFailure(t *testing.T) {
	a := &App{}
	a.refreshTok = "broken"
	calls := stubRefresh(t, backend.TokenResponse{AccessToken: "new"}, nil)
	a.refreshFailedAt = time.Now()
	a.refreshErr = backend.ErrLoginRejected

	if err := a.refresh(a.currentAccessToken(), true); !errors.Is(err, backend.ErrLoginRejected) {
		t.Errorf("err = %v, want the failure it is waiting out", err)
	}
	if *calls != 0 {
		t.Error("refresh tried again inside the cooldown")
	}
}

// A caller that arrives after someone else has already replaced the
// token has nothing to do - and must not spend the rotating refresh
// token a second time to find that out.
func TestRefreshIsSingleFlight(t *testing.T) {
	a := &App{}
	a.refreshTok = "good"
	a.accessToken = "new-token"

	// "old-token" is what this caller was rejected with; the token in
	// play has moved on, so this must succeed without a network call.
	if err := a.refresh("old-token", true); err != nil {
		t.Error("refresh did not recognise that the token had already been replaced")
	}
}

// The cooldown must expire, or one blip disables recovery for the rest
// of the session.
func TestRefreshRetriesOnceTheCooldownPasses(t *testing.T) {
	a := &App{refreshTok: "good", accessToken: "old"}
	a.refreshFailedAt = time.Now().Add(-2 * refreshRetryCooldown)
	a.refreshErr = backend.ErrNetwork
	stubRefresh(t, backend.TokenResponse{AccessToken: "new"}, nil)

	if err := a.refresh("old", false); err != nil {
		t.Errorf("err = %v, want a refresh once the cooldown is over", err)
	}
}

// stubRefresh stands in for Spotify's token endpoint and counts the calls.
func stubRefresh(t *testing.T, token backend.TokenResponse, err error) *int {
	t.Helper()
	calls := 0
	real := refreshToken
	refreshToken = func(string) (backend.TokenResponse, error) {
		calls++
		return token, err
	}
	t.Cleanup(func() { refreshToken = real })
	return &calls
}

// offlineApp is the app as a dropped connection leaves it: the token ran
// out while offline, and the last refresh failed seconds ago.
func offlineApp() *App {
	return &App{
		accessToken:     "expired",
		refreshTok:      "good",
		tokenExpiresAt:  time.Now().Add(-time.Minute),
		refreshFailedAt: time.Now().Add(-4 * time.Second),
		refreshErr:      fmt.Errorf("%w: dial tcp", backend.ErrNetwork),
	}
}

// Coming back online inside the refresh cooldown: the expired token goes
// out and earns a 401. That has to end in a refresh, not a browser tab,
// which is what it did after every longer spell without internet.
func TestComingBackOnlineRefreshesInsteadOfSigningIn(t *testing.T) {
	a := offlineApp()
	calls := stubRefresh(t, backend.TokenResponse{AccessToken: "new", ExpiresAt: time.Now().Add(time.Hour)}, nil)

	got, err := retryOnAuthFailure(a, func(token string) (string, error) {
		if token == "expired" {
			return "", playback.ErrAuthExpired
		}
		return token, nil
	})

	if err != nil || got != "new" {
		t.Errorf("got (%q, %v), want the read to work with the new token", got, err)
	}
	if *calls != 1 {
		t.Errorf("refreshed %d times, want 1", *calls)
	}
}

// ErrAuthExpired out of retryOnAuthFailure is what goes with a sign-in, so
// only a login Spotify turned down may come back as that.
func TestOnlyARejectedLoginAsksToSignIn(t *testing.T) {
	cases := []struct {
		name    string
		refresh error
		want    error
	}{
		{"still offline", fmt.Errorf("%w: dial tcp", backend.ErrNetwork), playback.ErrUnreachable},
		{"spotify having trouble", errors.New("spotify returned status 503"), playback.ErrSpotifyDown},
		{"login revoked", fmt.Errorf("%w: status 400", backend.ErrLoginRejected), playback.ErrAuthExpired},
	}
	for _, tc := range cases {
		a := offlineApp()
		stubRefresh(t, backend.TokenResponse{}, tc.refresh)
		_, err := retryOnAuthFailure(a, func(string) (int, error) { return 0, playback.ErrAuthExpired })
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}
