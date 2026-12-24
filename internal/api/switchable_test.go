package api

import (
	"context"
	"errors"
	"testing"

	"github.com/yboaron/atlas-ipam-dev/internal/service"
)

// stubBackend records that it was reached.
type stubBackend struct{ called bool }

func (s *stubBackend) Register(context.Context, service.RegisterInput) error {
	s.called = true
	return nil
}
func (s *stubBackend) Deregister(context.Context, string, string) error { s.called = true; return nil }
func (s *stubBackend) Allocate(context.Context, service.AllocateInput) (service.Allocation, bool, error) {
	s.called = true
	return service.Allocation{}, false, nil
}
func (s *stubBackend) Release(context.Context, string, string, string) error {
	s.called = true
	return nil
}
func (s *stubBackend) List(context.Context, string, string, string, int) (service.Page, error) {
	s.called = true
	return service.Page{}, nil
}
func (s *stubBackend) Status(context.Context) (service.Status, error) {
	s.called = true
	return service.Status{}, nil
}

// TestStandbyRefusesEverythingRetriably is the behaviour a client sees during
// a failover. ErrNotReady is what the handler turns into a 503 with
// Retry-After, which the contract already requires clients to retry -- so a
// standby must never answer with anything else, least of all a success.
func TestStandbyRefusesEverythingRetriably(t *testing.T) {
	var s SwitchableBackend
	ctx := context.Background()

	if s.Live() {
		t.Fatal("a fresh SwitchableBackend must not be live")
	}

	calls := map[string]func() error{
		"Register":   func() error { return s.Register(ctx, service.RegisterInput{}) },
		"Deregister": func() error { return s.Deregister(ctx, "n", "c") },
		"Allocate":   func() error { _, _, err := s.Allocate(ctx, service.AllocateInput{}); return err },
		"Release":    func() error { return s.Release(ctx, "n", "c", "w") },
		"List":       func() error { _, err := s.List(ctx, "n", "c", "", 0); return err },
		"Status":     func() error { _, err := s.Status(ctx); return err },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call()
			if !errors.Is(err, service.ErrNotReady) {
				t.Fatalf("want ErrNotReady so the client retries, got %v", err)
			}
		})
	}
}

func TestInstalledBackendIsReached(t *testing.T) {
	var s SwitchableBackend
	stub := &stubBackend{}
	s.Set(stub)

	if !s.Live() {
		t.Fatal("Live must report an installed backend")
	}
	if err := s.Register(context.Background(), service.RegisterInput{}); err != nil {
		t.Fatal(err)
	}
	if !stub.called {
		t.Fatal("the installed backend was not reached")
	}
}

// TestClearStopsServing covers losing leadership: the replica must go back to
// refusing rather than keep answering from allocator state another replica
// has moved on from.
func TestClearStopsServing(t *testing.T) {
	var s SwitchableBackend
	s.Set(&stubBackend{})
	s.Clear()

	if s.Live() {
		t.Fatal("Clear must stop the backend being live")
	}
	if err := s.Register(context.Background(), service.RegisterInput{}); !errors.Is(err, service.ErrNotReady) {
		t.Fatalf("want ErrNotReady after Clear, got %v", err)
	}
}
