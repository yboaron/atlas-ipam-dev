package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

// postgresDSN enables the Postgres leg of the contract test. It is opt-in
// because it needs a server; CI and the kind scripts set it, and the suite
// is skipped rather than failed when it is absent so a plain `go test` still
// works on a laptop.
//
// The database is wiped first: the contract test asserts on exact listings,
// so leftovers from a previous run would fail it for the wrong reason.
func postgresStore(t *testing.T) Store {
	t.Helper()
	dsn := os.Getenv("ATLAS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ATLAS_TEST_POSTGRES_DSN not set")
	}
	s, err := OpenPostgres(dsn)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	ss, ok := s.(*sqlStore)
	if !ok {
		t.Fatalf("OpenPostgres returned %T", s)
	}
	for _, table := range []string{"alloc_refs", "alloc_ips", "allocations", "pools"} {
		if _, err := ss.db.Exec("DELETE FROM " + table); err != nil {
			t.Fatalf("clean %s: %v", table, err)
		}
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func impls(t *testing.T) map[string]func() Store {
	return map[string]func() Store{
		"postgres": func() Store { return postgresStore(t) },
		"memory":   func() Store { return NewMemory() },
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

// TestConcurrentOpenCreatesSchemaOnce is a regression test for replicas
// starting at the same instant, which is what a Deployment with more than one
// pod does on every rollout.
//
// "CREATE TABLE IF NOT EXISTS" looked like it made this safe; it does not.
// The existence check and the catalogue insert are separate steps, so two
// connections can both pass the check and the loser fails with a duplicate
// key on pg_type_typname_nsp_index -- a crash loop on a completely healthy
// database. The schema advisory lock is what actually serialises it.
func TestConcurrentOpenCreatesSchemaOnce(t *testing.T) {
	dsn := os.Getenv("ATLAS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ATLAS_TEST_POSTGRES_DSN not set")
	}
	// Start from nothing: the race only exists when the tables are absent.
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, table := range []string{"alloc_refs", "alloc_ips", "allocations", "pools"} {
		if _, err := db.Exec("DROP TABLE IF EXISTS " + table + " CASCADE"); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}

	const replicas = 8
	var wg sync.WaitGroup
	errs := make(chan error, replicas)
	start := make(chan struct{})
	for i := 0; i < replicas; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // release them together, to actually collide
			s, err := OpenPostgres(dsn)
			if err != nil {
				errs <- err
				return
			}
			_ = s.Close()
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent open failed: %v", err)
	}

	// And the schema is actually usable afterwards, not merely un-erroring.
	s, err := OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SavePool(context.Background(),
		Pool{Network: "n", Subnets: []string{"10.0.0.0/24"}, Clusters: []string{"a"}}); err != nil {
		t.Fatalf("schema is not usable after concurrent creation: %v", err)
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
