package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// okHandler records whether the protected handler was reached.
func okHandler(reached *bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*reached = true
		w.WriteHeader(http.StatusOK)
	})
}

func doRequest(t *testing.T, mw func(http.Handler) http.Handler, authHeader string) (status int, reached bool) {
	t.Helper()
	h := mw(okHandler(&reached))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/scenarios", nil)
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, reached
}

func TestRequireToken_ValidToken(t *testing.T) {
	mw := RequireToken("s3cret")
	status, reached := doRequest(t, mw, "Bearer s3cret")
	if status != http.StatusOK {
		t.Fatalf("valid token: got status %d, want %d", status, http.StatusOK)
	}
	if !reached {
		t.Fatal("valid token: protected handler was not reached")
	}
}

func TestRequireToken_MissingHeader(t *testing.T) {
	mw := RequireToken("s3cret")
	status, reached := doRequest(t, mw, "")
	if status != http.StatusUnauthorized {
		t.Fatalf("missing header: got status %d, want %d", status, http.StatusUnauthorized)
	}
	if reached {
		t.Fatal("missing header: protected handler must not be reached")
	}
}

func TestRequireToken_WrongToken(t *testing.T) {
	mw := RequireToken("s3cret")
	status, reached := doRequest(t, mw, "Bearer wrong")
	if status != http.StatusUnauthorized {
		t.Fatalf("wrong token: got status %d, want %d", status, http.StatusUnauthorized)
	}
	if reached {
		t.Fatal("wrong token: protected handler must not be reached")
	}
}

func TestRequireToken_MalformedHeader(t *testing.T) {
	mw := RequireToken("s3cret")
	// No "Bearer " scheme prefix — should be rejected.
	status, reached := doRequest(t, mw, "s3cret")
	if status != http.StatusUnauthorized {
		t.Fatalf("malformed header: got status %d, want %d", status, http.StatusUnauthorized)
	}
	if reached {
		t.Fatal("malformed header: protected handler must not be reached")
	}
}

// An empty configured token is a misconfiguration; the middleware must
// fail closed and deny every request rather than accidentally allowing all.
func TestRequireToken_EmptyConfigDeniesAll(t *testing.T) {
	mw := RequireToken("")
	status, reached := doRequest(t, mw, "Bearer ")
	if status != http.StatusUnauthorized {
		t.Fatalf("empty config: got status %d, want %d", status, http.StatusUnauthorized)
	}
	if reached {
		t.Fatal("empty config: protected handler must not be reached")
	}
}
