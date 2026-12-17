package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func impls(t *testing.T) map[string]func() Store {
	return map[string]func() Store{
		"memory": func() Store { return NewMemory() },
		"sqlite": func() Store {
			s, err := OpenSQLite(filepath.Join(t.TempDir(), "ipam.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		},
		"sqlite-mem": func() Store {
			s, err := OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		},
	}
}

func ref(c, w string) Reference {
	return Reference{Cluster: c, WorkloadID: w, AllocatedAt: time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)}
}

func TestStoreContract(t *testing.T) {
	ctx := context.Background()
	for name, mk := range impls(t) {
		t.Run(name, func(t *testing.T) {
			t.Run("pools", func(t *testing.T) {
				s := mk()
				if _, err := s.GetPool(ctx, "n"); !errors.Is(err, ErrNotFound) {
					t.Fatalf("want ErrNotFound, got %v", err)
				}
				p := Pool{Network: "n", Subnets: []string{"10.0.0.0/24"}, ExcludeIPs: []string{"10.0.0.1"}, Clusters: []string{"a"}}
				if err := s.SavePool(ctx, p); err != nil {
					t.Fatal(err)
				}
				p.Clusters = []string{"a", "b"}
				if err := s.SavePool(ctx, p); err != nil {
					t.Fatal(err)
				}
				got, err := s.GetPool(ctx, "n")
				if err != nil || got.Network != "n" || !reflect.DeepEqual(got.Clusters, []string{"a", "b"}) || !reflect.DeepEqual(got.ExcludeIPs, []string{"10.0.0.1"}) {
					t.Fatalf("got %+v %v", got, err)
				}
				if l, _ := s.ListPools(ctx); len(l) != 1 {
					t.Fatalf("list %v", l)
				}
				_ = s.DeletePool(ctx, "n")
				_ = s.DeletePool(ctx, "n")
				if _, err := s.GetPool(ctx, "n"); !errors.Is(err, ErrNotFound) {
					t.Fatalf("want ErrNotFound, got %v", err)
				}
			})
			t.Run("allocations", func(t *testing.T) {
				s := mk()
				a := Allocation{ID: "1", Network: "n", Owner: "ns/claim", IPs: []string{"10.0.0.5"}, References: []Reference{ref("a", "w1")}}
				if err := s.SaveAllocation(ctx, a); err != nil {
					t.Fatal(err)
				}
				got, err := s.GetAllocationByRef(ctx, "n", "a", "w1")
				if err != nil || !reflect.DeepEqual(got, a) {
					t.Fatalf("got %+v want %+v (%v)", got, a, err)
				}
				if _, err := s.GetAllocationByRef(ctx, "n", "b", "w1"); !errors.Is(err, ErrNotFound) {
					t.Fatalf("want ErrNotFound got %v", err)
				}
				if got, err := s.FindAllocationByIP(ctx, "n", "10.0.0.5"); err != nil || got.ID != "1" {
					t.Fatalf("by ip: %+v %v", got, err)
				}
				if l, _ := s.FindAllocationsByOwner(ctx, "n", "ns/claim"); len(l) != 1 {
					t.Fatalf("by owner: %v", l)
				}
				if l, _ := s.FindAllocationsByOwner(ctx, "n", ""); len(l) != 0 {
					t.Fatalf("empty owner must never match: %v", l)
				}
				// uniqueness guards
				if err := s.SaveAllocation(ctx, Allocation{ID: "2", Network: "n", IPs: []string{"10.0.0.5"}, References: []Reference{ref("b", "x")}}); !errors.Is(err, ErrConflict) {
					t.Fatalf("dup ip: want ErrConflict, got %v", err)
				}
				if err := s.SaveAllocation(ctx, Allocation{ID: "2", Network: "n", IPs: []string{"10.0.0.6"}, References: []Reference{ref("a", "w1")}}); !errors.Is(err, ErrConflict) {
					t.Fatalf("dup ref: want ErrConflict, got %v", err)
				}
				if _, err := s.FindAllocationByIP(ctx, "n", "10.0.0.6"); !errors.Is(err, ErrNotFound) {
					t.Fatalf("failed save must not leave data behind: %v", err)
				}
				// update replaces refs
				a.References = []Reference{ref("a", "w1"), ref("b", "w9")}
				if err := s.SaveAllocation(ctx, a); err != nil {
					t.Fatal(err)
				}
				if got, _ := s.GetAllocationByRef(ctx, "n", "b", "w9"); got.ID != "1" || len(got.References) != 2 {
					t.Fatalf("%+v", got)
				}
				if err := s.DeleteAllocation(ctx, "n", "1"); err != nil {
					t.Fatal(err)
				}
				if err := s.DeleteAllocation(ctx, "n", "1"); err != nil {
					t.Fatal(err)
				}
				if _, err := s.FindAllocationByIP(ctx, "n", "10.0.0.5"); !errors.Is(err, ErrNotFound) {
					t.Fatalf("want ErrNotFound got %v", err)
				}
			})
			t.Run("cluster listing is scoped, ordered, keyset paginated", func(t *testing.T) {
				s := mk()
				for i := 0; i < 5; i++ {
					_ = s.SaveAllocation(ctx, Allocation{ID: fmt.Sprint("a", i), Network: "n", IPs: []string{fmt.Sprintf("10.0.0.%d", i+1)}, References: []Reference{ref("A", fmt.Sprintf("w%d", 4-i))}})
					_ = s.SaveAllocation(ctx, Allocation{ID: fmt.Sprint("b", i), Network: "n", IPs: []string{fmt.Sprintf("10.0.1.%d", i+1)}, References: []Reference{ref("B", fmt.Sprintf("x%d", i))}})
				}
				if n, _ := s.CountAllocationsByCluster(ctx, "n", "A"); n != 5 {
					t.Fatalf("count %d", n)
				}
				var seen []string
				after := ""
				for {
					page, err := s.ListAllocationsByCluster(ctx, "n", "A", after, 2)
					if err != nil {
						t.Fatal(err)
					}
					if len(page) == 0 {
						break
					}
					for _, a := range page {
						if a.ID[0] != 'a' {
							t.Fatalf("leaked %s", a.ID)
						}
						seen = append(seen, a.References[0].WorkloadID)
					}
					after = page[len(page)-1].References[0].WorkloadID
				}
				if !reflect.DeepEqual(seen, []string{"w0", "w1", "w2", "w3", "w4"}) {
					t.Fatalf("seen %v", seen)
				}
				if l, _ := s.ListAllocations(ctx, "n"); len(l) != 10 {
					t.Fatalf("all %d", len(l))
				}
			})
		})
	}
}

func TestSQLitePersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "p.db")
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.SavePool(ctx, Pool{Network: "n", Subnets: []string{"10.0.0.0/24"}, Clusters: []string{"a"}})
	_ = s.SaveAllocation(ctx, Allocation{ID: "1", Network: "n", IPs: []string{"10.0.0.2"}, References: []Reference{ref("a", "w")}})
	_ = s.Close()
	s, err = OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.GetAllocationByRef(ctx, "n", "a", "w"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetPool(ctx, "n"); err != nil {
		t.Fatal(err)
	}
}
