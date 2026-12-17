package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yboaron/atlas-ipam-dev/internal/api"
	"github.com/yboaron/atlas-ipam-dev/internal/auth"
	"github.com/yboaron/atlas-ipam-dev/internal/service"
)

// stubBackend is a test double proving the HTTP layer only needs Backend.
type stubBackend struct{ called bool }

func (b *stubBackend) Register(context.Context, service.RegisterInput) error {
	b.called = true
	return nil
}
func (b *stubBackend) Deregister(context.Context, string, string) error { b.called = true; return nil }
func (b *stubBackend) Allocate(context.Context, service.AllocateInput) (service.Allocation, bool, error) {
	b.called = true
	return service.Allocation{}, false, nil
}
func (b *stubBackend) Release(context.Context, string, string, string) error {
	b.called = true
	return nil
}
func (b *stubBackend) List(context.Context, string, string, string, int) (service.Page, error) {
	b.called = true
	return service.Page{}, nil
}
func (b *stubBackend) Status(context.Context) (service.Status, error) {
	b.called = true
	return service.Status{Ready: true}, nil
}

func TestAuthFailsClosedWhenNoAuthenticatorConfigured(t *testing.T) {
	be := &stubBackend{}
	h, err := api.NewHandler(api.Config{Backend: be})
	if !errors.Is(err, api.ErrNoAuthenticator) || h != nil {
		t.Fatalf("want ErrNoAuthenticator and no handler, got %v %v", h, err)
	}
	// and the config helper refuses an empty mode too
	if _, err := auth.New("", "", ""); !errors.Is(err, auth.ErrNotConfigured) {
		t.Fatalf("want ErrNotConfigured, got %v", err)
	}
}

func TestAuthRejectsUnauthenticatedAndMismatchedCallers(t *testing.T) {
	be := &stubBackend{}
	reject := auth.Func(func(*http.Request) (string, error) { return "", auth.ErrUnauthenticated })
	h, err := api.NewHandler(api.Config{Backend: be, Auth: reject})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/v1/status", "/v1/networks/n/clusters/A/allocations"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != 403 || rec.Header().Get("Content-Type") != "application/problem+json" {
			t.Fatalf("%s: %d %s", p, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	if be.called {
		t.Fatal("backend reached by unauthenticated request")
	}
}

func TestAuthStaticIdentityAndExplicitDisable(t *testing.T) {
	be := &stubBackend{}
	h, _ := api.NewHandler(api.Config{Backend: be, Auth: auth.Static{Cluster: "A"}})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/networks/n/clusters/A/allocations", nil))
	if rec.Code != 200 {
		t.Fatalf("static identity matching path: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/networks/n/clusters/B/allocations", nil))
	if rec.Code != 403 {
		t.Fatalf("static identity mismatch: %d", rec.Code)
	}
	h, err := api.NewHandler(api.Config{Backend: be, AuthDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/networks/n/clusters/B/allocations", nil))
	if rec.Code != 200 {
		t.Fatalf("explicitly disabled auth: %d", rec.Code)
	}
}
