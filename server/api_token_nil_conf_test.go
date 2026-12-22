package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// An incomplete ReplicationManager (no Conf) must not panic while handling a
// request: API-token authentication is simply disabled until a config exists.
// Regression test for #2000.
func TestAPITokenAuthDisabledWhenConfIsNil(t *testing.T) {
	repman := &ReplicationManager{}
	if repman.apiTokensEnabled() {
		t.Fatal("expected API tokens to be disabled when Conf is nil")
	}

	// A syntactically valid HS256 bearer must be recognised as an API-token
	// candidate and still be rejected without touching a nil Conf.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization",
		"Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ0ZXN0In0.signature")
	if token, isHMAC, ok := repman.apiTokenFromRequest(req); token != nil || !isHMAC || ok {
		t.Fatalf("expected no API token with nil Conf, got token=%v isHMAC=%v ok=%v", token, isHMAC, ok)
	}
}
