package service_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/yboaron/atlas-ipam-dev/internal/allocator"
	"github.com/yboaron/atlas-ipam-dev/internal/service"
	"github.com/yboaron/atlas-ipam-dev/internal/store"
)

func TestStateSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ipam.db")
	open := func() (*service.Service, *store.SQLite) {
		st, err := store.OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		svc, err := service.New(ctx, allocator.NewGoIPAM(ctx), st)
		if err != nil {
			t.Fatal(err)
		}
		return svc, st
	}
	svc, st := open()
	if err := svc.Register(ctx, service.RegisterInput{Network: "n", Cluster: "A", Subnets: []string{"10.0.0.0/29"}, ExcludeIPs: []string{"10.0.0.1"}}); err != nil {
		t.Fatal(err)
	}
	first, _, err := svc.Allocate(ctx, service.AllocateInput{Network: "n", Cluster: "A", WorkloadID: "w1"})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	svc, st = open()
	defer st.Close()
	again, created, err := svc.Allocate(ctx, service.AllocateInput{Network: "n", Cluster: "A", WorkloadID: "w1"})
	if err != nil || created || again.IPs[0] != first.IPs[0] {
		t.Fatalf("after restart: %+v created=%v err=%v", again, created, err)
	}
	// The restored IP must not be handed out again.
	seen := map[string]bool{first.IPs[0]: true}
	for i := 0; ; i++ {
		a, _, err := svc.Allocate(ctx, service.AllocateInput{Network: "n", Cluster: "A", WorkloadID: string(rune('a' + i))})
		if errors.Is(err, service.ErrExhausted) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if seen[a.IPs[0]] {
			t.Fatalf("duplicate %s after restart", a.IPs[0])
		}
		seen[a.IPs[0]] = true
	}
	if len(seen) != 5 { // /29: 6 usable, minus excluded .1
		t.Fatalf("want 5 addresses, got %d: %v", len(seen), seen)
	}
}

func TestErrorKinds(t *testing.T) {
	ctx := context.Background()
	svc, _ := service.New(ctx, allocator.NewSimple(), store.NewMemory())
	if _, _, err := svc.Allocate(ctx, service.AllocateInput{Network: "n", Cluster: "A", WorkloadID: "w"}); !errors.Is(err, service.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if err := svc.Register(ctx, service.RegisterInput{Network: "n", Cluster: "A"}); !errors.Is(err, service.ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
}
