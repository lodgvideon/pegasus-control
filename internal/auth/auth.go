// Package auth provides bearer-token authentication middleware for the
// pegasus-control HTTP API. The MVP uses a single shared secret configured via
// the -token flag; the constant-time comparison and fail-closed behavior here
// are the same primitives a future HMAC-signed-token scheme would build on.
package auth

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

const bearerPrefix = "Bearer "

// RequireToken returns middleware that allows a request through only when it
// carries an "Authorization: Bearer <token>" header matching the configured
// token. Any other case — missing header, wrong scheme, or wrong value —
// responds 401 and never calls next.
//
// If token is empty (a misconfiguration, since -token is required), the
// middleware fails closed and denies every request.
func RequireToken(token string) func(http.Handler) http.Handler {
	want := []byte(token)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(want) == 0 || !validBearer(r.Header.Get("Authorization"), want) {
				unauthorized(w)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// validBearer reports whether header is "Bearer <token>" with a token that
// equals want. The comparison is constant-time so an attacker cannot recover
// the secret byte-by-byte by measuring response latency.
func validBearer(header string, want []byte) bool {
	if !strings.HasPrefix(header, bearerPrefix) {
		return false
	}
	got := []byte(strings.TrimPrefix(header, bearerPrefix))
	return subtle.ConstantTimeCompare(got, want) == 1
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
}
