package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

const (
	linqOrigin  = "https://app.uselinq.xyz"
	otherOrigin = "https://evil.example"
)

func corsRequest(t *testing.T, s *Server, method, path, origin string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, nil)
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	s.withCORS(ok).ServeHTTP(w, r)
	return w
}

// F-09: an unlisted site's script must not be able to read anything outside
// the public discovery and SEP-10 routes.
func TestCORSRefusesUnlistedOriginOnPrivateRoutes(t *testing.T) {
	s := &Server{CORSAllowedOrigins: []string{linqOrigin}}
	for _, path := range []string{"/orders/x", "/v1/orders", "/v1/keys/rotate", "/admin/integrators", "/stellar/submit", "/reconciliation"} {
		for _, method := range []string{http.MethodGet, http.MethodOptions} {
			w := corsRequest(t, s, method, path, otherOrigin)
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("%s %s from %s: Access-Control-Allow-Origin = %q, want none", method, path, otherOrigin, got)
			}
			if got := w.Header().Get("Access-Control-Allow-Headers"); got != "" {
				t.Errorf("%s %s from %s: Access-Control-Allow-Headers = %q, want none", method, path, otherOrigin, got)
			}
		}
	}
}

// The web wallet submits sponsored transactions from the browser, so a listed
// origin gets its own origin echoed back, never "*".
func TestCORSEchoesListedOrigin(t *testing.T) {
	s := &Server{CORSAllowedOrigins: []string{linqOrigin}}
	for _, method := range []string{http.MethodPost, http.MethodOptions} {
		w := corsRequest(t, s, method, "/stellar/submit", linqOrigin)
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != linqOrigin {
			t.Errorf("%s: Access-Control-Allow-Origin = %q, want %q", method, got, linqOrigin)
		}
		if got := w.Header().Get("Vary"); got != "Origin" {
			t.Errorf("%s: Vary = %q, want Origin, or a cache could serve one origin's answer to another", method, got)
		}
	}
	if w := corsRequest(t, s, http.MethodOptions, "/stellar/submit", linqOrigin); w.Code != http.StatusNoContent {
		t.Errorf("preflight status = %d, want 204", w.Code)
	}
}

// SEP-1 requires stellar.toml to be readable from any origin, and SEP-10 is
// called by other wallets; both stay open whatever the allowlist says.
func TestCORSPublicRoutesStayOpen(t *testing.T) {
	s := &Server{}
	for _, path := range []string{"/.well-known/stellar.toml", "/sep10/auth", "/stellar/trustline"} {
		w := corsRequest(t, s, http.MethodGet, path, otherOrigin)
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("%s: Access-Control-Allow-Origin = %q, want *", path, got)
		}
	}
}

// Server-to-server callers send no Origin; CORS must not change their answer.
func TestCORSNoOriginPassesThrough(t *testing.T) {
	s := &Server{CORSAllowedOrigins: []string{linqOrigin}}
	w := corsRequest(t, s, http.MethodGet, "/orders/x", "")
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("Access-Control-Allow-Origin = %q, want none", got)
	}
}

// The real router uses the allowlist, not the old wildcard.
func TestRoutesApplyCORSAllowlist(t *testing.T) {
	s, _ := testServer(t)
	s.CORSAllowedOrigins = []string{linqOrigin}
	r := httptest.NewRequest(http.MethodGet, "/orders/order-x", nil)
	r.Header.Set("X-API-Key", s.OrdersAPIKey)
	r.Header.Set("Origin", otherOrigin)
	w := httptest.NewRecorder()
	s.Routes().ServeHTTP(w, r)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("Access-Control-Allow-Origin = %q, want none", got)
	}
}
