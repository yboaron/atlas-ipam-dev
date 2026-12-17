package allocator

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"
)

func impls() map[string]func() Allocator {
	return map[string]func() Allocator{
		"goipam": func() Allocator { return NewGoIPAM(context.Background()) },
		"simple": func() Allocator { return NewSimple() },
	}
}

func pfx(s string) netip.Prefix { return netip.MustParsePrefix(s) }
func ip(s string) netip.Addr    { return netip.MustParseAddr(s) }

func TestAllocatorContract(t *testing.T) {
	ctx := context.Background()
	for name, mk := range impls() {
		t.Run(name, func(t *testing.T) {
			t.Run("pool lifecycle", func(t *testing.T) {
				a := mk()
				if err := a.CreatePool(ctx, "n", []netip.Prefix{pfx("10.0.0.0/24")}, nil); err != nil {
					t.Fatal(err)
				}
				if err := a.CreatePool(ctx, "n", []netip.Prefix{pfx("10.0.0.0/24")}, nil); !errors.Is(err, ErrPoolExists) {
					t.Fatalf("want ErrPoolExists, got %v", err)
				}
				if _, err := a.Allocate(ctx, "zzz", pfx("10.0.0.0/24")); !errors.Is(err, ErrPoolNotFound) {
					t.Fatalf("want ErrPoolNotFound, got %v", err)
				}
				if err := a.DeletePool(ctx, "n"); err != nil {
					t.Fatal(err)
				}
				if err := a.DeletePool(ctx, "n"); err != nil {
					t.Fatal(err)
				}
				if err := a.CreatePool(ctx, "n", []netip.Prefix{pfx("10.0.0.0/24")}, nil); err != nil {
					t.Fatalf("recreate: %v", err)
				}
			})
			t.Run("networks are isolated", func(t *testing.T) {
				a := mk()
				for _, n := range []string{"a", "b"} {
					if err := a.CreatePool(ctx, n, []netip.Prefix{pfx("10.0.0.0/24")}, nil); err != nil {
						t.Fatal(err)
					}
				}
				x, _ := a.Allocate(ctx, "a", pfx("10.0.0.0/24"))
				y, _ := a.Allocate(ctx, "b", pfx("10.0.0.0/24"))
				if x != y {
					t.Fatalf("separate networks should each start fresh: %s %s", x, y)
				}
			})
			t.Run("exhaustion, release and reuse", func(t *testing.T) {
				a := mk()
				_ = a.CreatePool(ctx, "n", []netip.Prefix{pfx("10.0.0.0/30")}, nil)
				var got []netip.Addr
				for i := 0; i < 2; i++ {
					x, err := a.Allocate(ctx, "n", pfx("10.0.0.0/30"))
					if err != nil {
						t.Fatal(err)
					}
					got = append(got, x)
				}
				if got[0] == got[1] {
					t.Fatal("duplicate address")
				}
				if _, err := a.Allocate(ctx, "n", pfx("10.0.0.0/30")); !errors.Is(err, ErrExhausted) {
					t.Fatalf("want ErrExhausted, got %v", err)
				}
				u, _ := a.Usage(ctx, "n")
				if u[0].Allocated != 2 || !u[0].AvailableKnown || u[0].Available != 0 {
					t.Fatalf("usage %+v", u[0])
				}
				if err := a.Release(ctx, "n", got[0]); err != nil {
					t.Fatal(err)
				}
				if err := a.Release(ctx, "n", got[0]); err != nil {
					t.Fatalf("release must be idempotent: %v", err)
				}
				x, err := a.Allocate(ctx, "n", pfx("10.0.0.0/30"))
				if err != nil || x != got[0] {
					t.Fatalf("want %s again, got %s (%v)", got[0], x, err)
				}
			})
			t.Run("specific and exclusions", func(t *testing.T) {
				a := mk()
				excl := []netip.Prefix{pfx("10.0.0.1/32"), pfx("10.0.0.16/28")}
				_ = a.CreatePool(ctx, "n", []netip.Prefix{pfx("10.0.0.0/24")}, excl)
				if err := a.AllocateSpecific(ctx, "n", ip("10.0.0.50")); err != nil {
					t.Fatal(err)
				}
				if err := a.AllocateSpecific(ctx, "n", ip("10.0.0.50")); !errors.Is(err, ErrAddressInUse) {
					t.Fatalf("want in use, got %v", err)
				}
				for _, bad := range []string{"10.0.0.1", "10.0.0.20", "10.0.0.0", "10.0.0.255"} {
					if err := a.AllocateSpecific(ctx, "n", ip(bad)); !errors.Is(err, ErrAddressExcluded) {
						t.Fatalf("%s: want excluded, got %v", bad, err)
					}
				}
				if err := a.AllocateSpecific(ctx, "n", ip("10.1.0.1")); !errors.Is(err, ErrOutOfRange) {
					t.Fatalf("want out of range, got %v", err)
				}
				// Dynamic allocation never returns an excluded address.
				for i := 0; i < 200; i++ {
					x, err := a.Allocate(ctx, "n", pfx("10.0.0.0/24"))
					if err != nil {
						t.Fatalf("alloc %d: %v", i, err)
					}
					if isExcluded(minimalExcluded(excl), x) {
						t.Fatalf("handed out excluded %s", x)
					}
				}
				u, _ := a.Usage(ctx, "n")
				// 254 usable - 1 (.1) - 16 (/28) = 237 ; 201 allocated.
				if u[0].Allocated != 201 || u[0].Available != 36 {
					t.Fatalf("usage %+v", u[0])
				}
			})
			t.Run("dual stack", func(t *testing.T) {
				a := mk()
				_ = a.CreatePool(ctx, "n", []netip.Prefix{pfx("10.0.0.0/24"), pfx("fd00::/64")}, nil)
				v4, err4 := a.Allocate(ctx, "n", pfx("10.0.0.0/24"))
				v6, err6 := a.Allocate(ctx, "n", pfx("fd00::/64"))
				if err4 != nil || err6 != nil || !v4.Is4() || !v6.Is6() {
					t.Fatalf("%v %v %v %v", v4, err4, v6, err6)
				}
				u, _ := a.Usage(ctx, "n")
				if len(u) != 2 || u[1].AvailableKnown {
					t.Fatalf("usage %+v", u)
				}
			})
			t.Run("concurrent allocation is unique", func(t *testing.T) {
				a := mk()
				_ = a.CreatePool(ctx, "n", []netip.Prefix{pfx("10.0.0.0/24")}, nil)
				var mu sync.Mutex
				seen := map[netip.Addr]bool{}
				var wg sync.WaitGroup
				for i := 0; i < 50; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						x, err := a.Allocate(ctx, "n", pfx("10.0.0.0/24"))
						if err != nil {
							t.Error(err)
							return
						}
						mu.Lock()
						defer mu.Unlock()
						if seen[x] {
							t.Errorf("duplicate %s", x)
						}
						seen[x] = true
					}()
				}
				wg.Wait()
			})
		})
	}
}
