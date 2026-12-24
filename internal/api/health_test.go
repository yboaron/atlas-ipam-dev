package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func healthCode(t *testing.T, h http.Handler, path string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code
}

// TestReadyzTracksLeadership is what a Service's endpoints follow: a standby
// must drop out so traffic only reaches the replica that can serve it.
func TestReadyzTracksLeadership(t *testing.T) {
	leading := false
	h := NewHealthHandler(func() bool { return leading })

	if got := healthCode(t, h, "/readyz"); got != http.StatusServiceUnavailable {
		t.Fatalf("a standby must not be ready, got %d", got)
	}
	leading = true
	if got := healthCode(t, h, "/readyz"); got != http.StatusOK {
		t.Fatalf("the leader must be ready, got %d", got)
	}
	leading = false
	if got := healthCode(t, h, "/readyz"); got != http.StatusServiceUnavailable {
		t.Fatalf("a replica that lost leadership must stop being ready, got %d", got)
	}
}

// TestLivezIgnoresLeadership guards the mistake that turns a warm standby
// into a crash loop: if liveness tracked leadership, kubelet would restart
// every replica that is merely not the leader, and there would be nothing
// left to take over.
func TestLivezIgnoresLeadership(t *testing.T) {
	h := NewHealthHandler(func() bool { return false })
	if got := healthCode(t, h, "/livez"); got != http.StatusOK {
		t.Fatalf("a standby is alive and must not be restarted, got %d", got)
	}
}

// TestHealthNeedsNoCredentials is the whole reason these live on their own
// port. kubelet has no client certificate, so a probe against the mTLS API
// port fails for the leader exactly as it does for a standby -- leaving
// every replica NotReady and the Service with no endpoints at all. These
// handlers must never grow an auth check.
func TestHealthNeedsNoCredentials(t *testing.T) {
	h := NewHealthHandler(func() bool { return true })
	for _, path := range []string{"/livez", "/readyz"} {
		rec := httptest.NewRecorder()
		// No headers, no TLS state: exactly what kubelet sends.
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s must answer an unauthenticated probe, got %d", path, rec.Code)
		}
	}
}

// TestHealthHandlerDefaultsToReady covers the non-elected server, which is
// always the writer; reporting otherwise would mean nothing routes to it.
func TestHealthHandlerDefaultsToReady(t *testing.T) {
	h := NewHealthHandler(nil)
	if got := healthCode(t, h, "/readyz"); got != http.StatusOK {
		t.Fatalf("got %d", got)
	}
}

func TestHealthHandlerRejectsUnknownPaths(t *testing.T) {
	h := NewHealthHandler(func() bool { return true })
	if got := healthCode(t, h, "/v1/status"); got != http.StatusNotFound {
		t.Fatalf("the health port must not serve the API, got %d", got)
	}
}
