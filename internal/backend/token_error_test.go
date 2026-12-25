package backend

import (
	"errors"
	"testing"
)

// Only Spotify turning the login down may lead to a browser login.
func TestTokenErrorTellsARejectedLoginFromABadMoment(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		rejected bool
	}{
		{"revoked", 400, `{"error":"invalid_grant","error_description":"Refresh token revoked"}`, true},
		{"rate limited", 429, `{"error":"too_many_requests"}`, false},
		{"server error", 503, `{"error":"server_error"}`, false},
		{"captive portal", 400, `<html>Sign in to the Wi-Fi</html>`, false},
	}
	for _, tc := range cases {
		if got := errors.Is(tokenError(tc.status, []byte(tc.body)), ErrLoginRejected); got != tc.rejected {
			t.Errorf("%s: rejected = %v, want %v", tc.name, got, tc.rejected)
		}
	}
}
