// Package auth identifies the calling cluster of an HTTP request.
//
// v1 deliberately has no mTLS. The Authenticator interface is the seam where a
// certificate based implementation will plug in later. Everything here fails
// closed: no credential, no identity.
package auth

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

var (
	// ErrUnauthenticated is returned when the request carries no usable identity.
	ErrUnauthenticated = errors.New("auth: no cluster identity")
	// ErrNotConfigured is returned by New when authentication is required but
	// no implementation was selected.
	ErrNotConfigured = errors.New("auth: enabled but no authenticator configured")
)

// Authenticator derives the calling cluster's identity from a request.
type Authenticator interface {
	// Authenticate returns the cluster identity or an error wrapping
	// ErrUnauthenticated. It must never return an empty identity with a nil
	// error.
	Authenticate(r *http.Request) (cluster string, err error)
}

// Func adapts a function to an Authenticator (handy as a test double).
type Func func(r *http.Request) (string, error)

// Authenticate implements Authenticator.
func (f Func) Authenticate(r *http.Request) (string, error) { return f(r) }

// DefaultHeader is the header read by Header when none is configured.
const DefaultHeader = "X-Cluster-Identity"

// Header trusts a request header carrying the cluster identity. It is a DEV
// implementation: anyone who can reach the server can claim any identity, so it
// must only sit behind a trusted proxy or be used in development.
type Header struct{ Name string }

// Authenticate implements Authenticator.
func (h Header) Authenticate(r *http.Request) (string, error) {
	name := h.Name
	if name == "" {
		name = DefaultHeader
	}
	id := strings.TrimSpace(r.Header.Get(name))
	if id == "" {
		return "", fmt.Errorf("missing %s header: %w", name, ErrUnauthenticated)
	}
	return id, nil
}

// Static maps every request to one configured cluster identity. DEV only.
type Static struct{ Cluster string }

// Authenticate implements Authenticator.
func (s Static) Authenticate(*http.Request) (string, error) {
	if s.Cluster == "" {
		return "", fmt.Errorf("static identity is empty: %w", ErrUnauthenticated)
	}
	return s.Cluster, nil
}

// New builds an Authenticator from a mode name: "header" or "static". Any other
// mode, including the empty one, is an error so that a misconfiguration can
// never degrade into "allow everything".
func New(mode, headerName, staticCluster string) (Authenticator, error) {
	switch mode {
	case "header":
		return Header{Name: headerName}, nil
	case "static":
		if staticCluster == "" {
			return nil, errors.New("auth: static mode requires a cluster identity")
		}
		return Static{Cluster: staticCluster}, nil
	case "":
		return nil, ErrNotConfigured
	default:
		return nil, fmt.Errorf("auth: unknown mode %q: %w", mode, ErrNotConfigured)
	}
}
