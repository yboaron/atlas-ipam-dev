// Package api is the HTTP/JSON layer implementing api/openapi.yaml (OKEP-6831
// external IPAM plugin contract, v1). It depends on a small Backend interface
// and on the auth package only; it knows nothing about allocator or store types.
package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yboaron/atlas-ipam-dev/internal/auth"
	"github.com/yboaron/atlas-ipam-dev/internal/service"
)

// Backend is what the HTTP layer needs from the business logic.
type Backend interface {
	Register(ctx context.Context, in service.RegisterInput) error
	Deregister(ctx context.Context, network, cluster string) error
	Allocate(ctx context.Context, in service.AllocateInput) (service.Allocation, bool, error)
	Release(ctx context.Context, network, cluster, workloadID string) error
	List(ctx context.Context, network, cluster, after string, limit int) (service.Page, error)
	Status(ctx context.Context) (service.Status, error)
}

// ErrNoAuthenticator is returned by NewHandler when authentication is enabled
// but no Authenticator was supplied (fail closed).
var ErrNoAuthenticator = errors.New("api: authentication enabled but no Authenticator configured")

// Config configures the handler.
type Config struct {
	Backend Backend
	// Auth identifies callers. It may only be nil when AuthDisabled is true.
	Auth auth.Authenticator
	// AuthDisabled explicitly turns authentication off: the {cluster} path
	// value is then trusted. Development only.
	AuthDisabled bool
	// RetryAfter is advertised on retriable 503/409 responses (default 5s).
	RetryAfter time.Duration
	Logger     *slog.Logger
}

type server struct {
	be         Backend
	auth       auth.Authenticator
	retryAfter string
	log        *slog.Logger
}

var networkRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

const maxBody = 1 << 20

// NewHandler builds the HTTP handler. It refuses to build when authentication is
// enabled without an Authenticator.
func NewHandler(cfg Config) (http.Handler, error) {
	if cfg.Backend == nil {
		return nil, errors.New("api: nil Backend")
	}
	if cfg.Auth == nil && !cfg.AuthDisabled {
		return nil, ErrNoAuthenticator
	}
	if cfg.RetryAfter <= 0 {
		cfg.RetryAfter = 5 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &server{
		be: cfg.Backend, auth: cfg.Auth, log: cfg.Logger,
		retryAfter: strconv.Itoa(int(cfg.RetryAfter.Seconds())),
	}
	if cfg.AuthDisabled {
		s.auth = nil
	}
	mux := http.NewServeMux()
	const (
		cl    = "/v1/networks/{network}/clusters/{cluster}"
		allo  = cl + "/allocations"
		alloc = allo + "/{workload_id}"
	)
	mux.HandleFunc("PUT "+cl, s.cluster(s.register))
	mux.HandleFunc("DELETE "+cl, s.cluster(s.deregister))
	mux.HandleFunc(cl, s.methodNotAllowed("PUT, DELETE"))
	mux.HandleFunc("POST "+allo, s.cluster(s.allocate))
	mux.HandleFunc("GET "+allo, s.cluster(s.list))
	mux.HandleFunc(allo, s.methodNotAllowed("GET, POST"))
	mux.HandleFunc("DELETE "+alloc, s.cluster(s.release))
	mux.HandleFunc(alloc, s.methodNotAllowed("DELETE"))
	mux.HandleFunc("GET /v1/status", s.status)
	mux.HandleFunc("/v1/status", s.methodNotAllowed("GET"))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.problem(w, r, http.StatusNotFound, "no such endpoint")
	})
	return mux, nil
}

func (s *server) methodNotAllowed(allow string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", allow)
		s.problem(w, r, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// cluster wraps handlers addressed by {network}/{cluster}: it authenticates the
// caller, rejects a mismatching {cluster} with 403 and validates path values.
func (s *server) cluster(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cluster := r.PathValue("cluster")
		if s.auth != nil {
			id, err := s.auth.Authenticate(r)
			if err != nil || id == "" {
				s.problem(w, r, http.StatusForbidden, "caller identity could not be established")
				return
			}
			if id != cluster {
				s.problem(w, r, http.StatusForbidden, "caller identity does not match the {cluster} path value")
				return
			}
		}
		if cluster == "" {
			s.problem(w, r, http.StatusBadRequest, "cluster must not be empty")
			return
		}
		if !networkRE.MatchString(r.PathValue("network")) {
			s.problem(w, r, http.StatusBadRequest, "network must be an RFC 1123 label")
			return
		}
		h(w, r)
	}
}

func (s *server) register(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if !s.decode(w, r, &req) {
		return
	}
	err := s.be.Register(r.Context(), service.RegisterInput{
		Network: r.PathValue("network"), Cluster: r.PathValue("cluster"),
		Subnets: req.Subnets, ExcludeIPs: req.ExcludeIPs, ExcludeSubnets: req.ExcludeSubnets,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) deregister(w http.ResponseWriter, r *http.Request) {
	if err := s.be.Deregister(r.Context(), r.PathValue("network"), r.PathValue("cluster")); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) allocate(w http.ResponseWriter, r *http.Request) {
	var req allocateRequest
	if !s.decode(w, r, &req) {
		return
	}
	a, created, err := s.be.Allocate(r.Context(), service.AllocateInput{
		Network: r.PathValue("network"), Cluster: r.PathValue("cluster"),
		WorkloadID: req.WorkloadID, Owner: req.Owner, RequestedIPs: req.RequestedIPs, Metadata: req.Metadata,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}
	s.json(w, code, toAllocation(a))
}

func (s *server) release(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("workload_id")
	if id == "" {
		s.problem(w, r, http.StatusBadRequest, "workload_id must not be empty")
		return
	}
	if err := s.be.Release(r.Context(), r.PathValue("network"), r.PathValue("cluster"), id); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

const tokenPrefix = "v1:"

func encodeToken(workload string) string {
	if workload == "" {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString([]byte(tokenPrefix + workload))
}

func decodeToken(tok string) (string, error) {
	if tok == "" {
		return "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil || !strings.HasPrefix(string(b), tokenPrefix) {
		return "", errors.New("invalid continue token")
	}
	return strings.TrimPrefix(string(b), tokenPrefix), nil
}

func (s *server) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			s.problem(w, r, http.StatusBadRequest, "limit must be an integer >= 1")
			return
		}
		limit = n
	}
	after, err := decodeToken(q.Get("continue"))
	if err != nil {
		s.problem(w, r, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.be.List(r.Context(), r.PathValue("network"), r.PathValue("cluster"), after, limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := allocationList{References: make([]allocation, 0, len(page.Items)), Continue: encodeToken(page.Continue)}
	for _, a := range page.Items {
		out.References = append(out.References, toAllocation(a))
	}
	s.json(w, http.StatusOK, out)
}

func (s *server) status(w http.ResponseWriter, r *http.Request) {
	if s.auth != nil {
		if id, err := s.auth.Authenticate(r); err != nil || id == "" {
			s.problem(w, r, http.StatusForbidden, "caller identity could not be established")
			return
		}
	}
	st, err := s.be.Status(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := status{
		Ready: st.Ready, APIVersion: "v1", SupportedAPIVersions: []string{"v1"},
		Capabilities: []string{"owner-references", "requested-ips"},
		Pools:        map[string]pool{},
	}
	for name, p := range st.Pools {
		po := pool{Subnets: p.Subnets, Usage: map[string]poolUsageByFamily{}}
		for fam, u := range p.Usage {
			po.Usage[fam] = poolUsageByFamily{Allocated: u.Allocated, Available: u.Available}
		}
		out.Pools[name] = po
	}
	s.json(w, http.StatusOK, out)
}

func toAllocation(a service.Allocation) allocation {
	out := allocation{WorkloadID: a.WorkloadID, Network: a.Network, IPs: a.IPs, Owner: a.Owner, References: []reference{}}
	for _, r := range a.References {
		out.References = append(out.References, reference{WorkloadID: r.WorkloadID, Cluster: r.Cluster, AllocatedAt: r.AllocatedAt})
	}
	return out
}

func (s *server) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	// Unknown fields are ignored on purpose (API versioning rules).
	if err := dec.Decode(v); err != nil {
		s.problem(w, r, http.StatusBadRequest, "malformed JSON body: "+err.Error())
		return false
	}
	return true
}

func (s *server) json(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.log.Warn("write response", "err", err)
	}
}

// fail maps service errors to problem responses.
func (s *server) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, service.ErrInvalid):
		s.problem(w, r, http.StatusBadRequest, err.Error())
	case errors.Is(err, service.ErrNotFound):
		s.problem(w, r, http.StatusNotFound, err.Error())
	case errors.Is(err, service.ErrNotEmpty):
		w.Header().Set("Retry-After", s.retryAfter)
		s.problem(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, service.ErrConflict):
		s.problem(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, service.ErrExhausted), errors.Is(err, service.ErrNotReady):
		w.Header().Set("Retry-After", s.retryAfter)
		s.problem(w, r, http.StatusServiceUnavailable, err.Error())
	default:
		s.log.Error("internal error", "method", r.Method, "path", r.URL.Path, "err", err)
		s.problem(w, r, http.StatusInternalServerError, "internal error")
	}
}

func (s *server) problem(w http.ResponseWriter, r *http.Request, code int, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(code)
	p := problem{Type: "about:blank", Title: http.StatusText(code), Status: code, Detail: detail, Instance: r.URL.Path}
	if err := json.NewEncoder(w).Encode(p); err != nil {
		s.log.Warn("write problem", "err", err)
	}
}
