package api

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/yboaron/atlas-ipam-dev/internal/service"
)

// SwitchableBackend is a Backend whose implementation is installed and
// removed at runtime, so the HTTP server can be listening before this
// replica has any business answering.
//
// It exists for leader election. A standby still listens, so it is a warm
// spare that can take over without a restart, but it must not answer: its
// allocator state is rebuilt only on becoming leader and is otherwise stale.
// Until a backend is installed every call fails with service.ErrNotReady,
// which the handler maps to a retriable 503 with Retry-After -- a response
// the OKEP contract already requires clients to retry, so a failover looks to
// cluster-manager like a brief slow patch rather than an error.
//
// This covers /v1/status too, which is deliberate: pointing a readiness probe
// at it takes the standby out of a Service's endpoints, so traffic reaches
// the leader directly instead of being load-balanced onto a replica that can
// only answer 503. The 503 is then the backstop for the window between a
// leadership change and endpoints catching up, not the steady state.
//
// Safe for concurrent use: requests are served while leadership changes.
type SwitchableBackend struct {
	current atomic.Pointer[Backend]
}

var _ Backend = (*SwitchableBackend)(nil)

// Set installs b as the live backend. Passing nil is not allowed; use Clear.
func (s *SwitchableBackend) Set(b Backend) {
	if b == nil {
		panic("api: SwitchableBackend.Set(nil); use Clear")
	}
	s.current.Store(&b)
}

// Clear removes the live backend, so every subsequent call is a 503 until
// Set is called again.
func (s *SwitchableBackend) Clear() { s.current.Store(nil) }

// Live reports whether a backend is installed.
func (s *SwitchableBackend) Live() bool { return s.current.Load() != nil }

func (s *SwitchableBackend) get() (Backend, error) {
	if b := s.current.Load(); b != nil {
		return *b, nil
	}
	return nil, fmt.Errorf("this replica is not the leader: %w", service.ErrNotReady)
}

// Register implements Backend.
func (s *SwitchableBackend) Register(ctx context.Context, in service.RegisterInput) error {
	b, err := s.get()
	if err != nil {
		return err
	}
	return b.Register(ctx, in)
}

// Deregister implements Backend.
func (s *SwitchableBackend) Deregister(ctx context.Context, network, cluster string) error {
	b, err := s.get()
	if err != nil {
		return err
	}
	return b.Deregister(ctx, network, cluster)
}

// Allocate implements Backend.
func (s *SwitchableBackend) Allocate(ctx context.Context, in service.AllocateInput) (service.Allocation, bool, error) {
	b, err := s.get()
	if err != nil {
		return service.Allocation{}, false, err
	}
	return b.Allocate(ctx, in)
}

// Release implements Backend.
func (s *SwitchableBackend) Release(ctx context.Context, network, cluster, workloadID string) error {
	b, err := s.get()
	if err != nil {
		return err
	}
	return b.Release(ctx, network, cluster, workloadID)
}

// List implements Backend.
func (s *SwitchableBackend) List(ctx context.Context, network, cluster, after string, limit int) (service.Page, error) {
	b, err := s.get()
	if err != nil {
		return service.Page{}, err
	}
	return b.List(ctx, network, cluster, after, limit)
}

// Status implements Backend.
func (s *SwitchableBackend) Status(ctx context.Context) (service.Status, error) {
	b, err := s.get()
	if err != nil {
		return service.Status{}, err
	}
	return b.Status(ctx)
}
