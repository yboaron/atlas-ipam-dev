package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAuthenticators(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Cluster-Identity", " east ")
	r2 := httptest.NewRequest(http.MethodGet, "/", nil)
	r2.Header.Set("X-Who", "west")
	tests := []struct {
		name string
		a    Authenticator
		r    *http.Request
		want string
		fail bool
	}{
		{"header default", Header{}, r, "east", false},
		{"header custom", Header{Name: "X-Who"}, r2, "west", false},
		{"header missing", Header{}, r2, "", true},
		{"static", Static{Cluster: "c"}, r, "c", false},
		{"static empty", Static{}, r, "", true},
		{"func", Func(func(*http.Request) (string, error) { return "f", nil }), r, "f", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.a.Authenticate(tc.r)
			if tc.fail {
				if !errors.Is(err, ErrUnauthenticated) || got != "" {
					t.Fatalf("want ErrUnauthenticated, got %q %v", got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q %v", got, err)
			}
		})
	}
}

func TestNewFailsClosed(t *testing.T) {
	// "none" is handled by the caller, not here: New must not invent an
	// authenticator for a mode it does not know.
	for _, mode := range []string{"", "none", "bogus"} {
		if a, err := New(mode, "", ""); err == nil || a != nil || !errors.Is(err, ErrNotConfigured) && mode == "" {
			t.Fatalf("mode %q: want error, got %v %v", mode, a, err)
		}
	}
	if _, err := New("static", "", ""); err == nil {
		t.Fatal("static without identity must fail")
	}
	if a, err := New("header", "", ""); err != nil || a == nil {
		t.Fatal(err)
	}
	if a, err := New("mtls", "", ""); err != nil || a == nil {
		t.Fatalf("mtls must be a usable mode: %v %v", a, err)
	}
}
