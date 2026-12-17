// Package allocator defines the IP address allocation engine abstraction.
//
// The interface speaks only in standard library types (net/netip) so that it
// does not leak engine, store, or HTTP types. Implementations must be safe for
// concurrent use.
package allocator

import (
	"context"
	"errors"
	"net/netip"
)

var (
	// ErrPoolNotFound is returned when the network has no pool.
	ErrPoolNotFound = errors.New("allocator: pool not found")
	// ErrPoolExists is returned by CreatePool for an already-created pool.
	ErrPoolExists = errors.New("allocator: pool already exists")
	// ErrExhausted is returned when no free address is left.
	ErrExhausted = errors.New("allocator: pool exhausted")
	// ErrAddressInUse is returned when a specific address is already taken.
	ErrAddressInUse = errors.New("allocator: address already in use")
	// ErrAddressExcluded is returned for an excluded address (hard exclusion).
	ErrAddressExcluded = errors.New("allocator: address excluded")
	// ErrOutOfRange is returned for an address outside every pool subnet.
	ErrOutOfRange = errors.New("allocator: address outside pool subnets")
)

// Usage reports address usage of one subnet of a pool.
type Usage struct {
	Subnet    netip.Prefix
	Allocated uint64
	// Available is only meaningful when AvailableKnown is true; it is not
	// known for address spaces too large to count (for example a /64).
	Available      uint64
	AvailableKnown bool
}

// Allocator hands out addresses from per-network pools. A pool consists of one
// subnet per address family plus a set of hard exclusions that are never
// allocated, neither dynamically nor on request.
type Allocator interface {
	// CreatePool creates the pool for network. excluded holds prefixes
	// (single addresses are /32 or /128) that must never be handed out.
	CreatePool(ctx context.Context, network string, subnets, excluded []netip.Prefix) error
	// DeletePool drops the pool and all of its allocation state. Deleting an
	// unknown pool is a no-op.
	DeletePool(ctx context.Context, network string) error
	// Allocate returns the next free address of subnet.
	Allocate(ctx context.Context, network string, subnet netip.Prefix) (netip.Addr, error)
	// AllocateSpecific marks exactly ip as used.
	AllocateSpecific(ctx context.Context, network string, ip netip.Addr) error
	// Release frees ip. Releasing a free address is a no-op.
	Release(ctx context.Context, network string, ip netip.Addr) error
	// Usage returns per-subnet usage for the pool.
	Usage(ctx context.Context, network string) ([]Usage, error)
}

// hostBits returns the number of host bits of p.
func hostBits(p netip.Prefix) int { return p.Addr().BitLen() - p.Bits() }

// sizeKnown reports whether the address count of p fits comfortably in uint64.
func sizeKnown(p netip.Prefix) bool { return hostBits(p) < 63 }

// minimalExcluded drops excluded prefixes that are covered by another one and
// masks the rest, so that counts do not double count.
func minimalExcluded(in []netip.Prefix) []netip.Prefix {
	var out []netip.Prefix
	for i, a := range in {
		a = a.Masked()
		covered := false
		for j, b := range in {
			b = b.Masked()
			if i == j || a.Addr().BitLen() != b.Addr().BitLen() {
				continue
			}
			if b.Bits() < a.Bits() && b.Contains(a.Addr()) || (b == a && j < i) {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, a)
		}
	}
	return out
}

func isExcluded(excluded []netip.Prefix, ip netip.Addr) bool {
	for _, p := range excluded {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// excludedCount counts excluded addresses inside subnet, ignoring addresses in
// skip (already unusable for another reason).
func excludedCount(subnet netip.Prefix, excluded []netip.Prefix, skip []netip.Addr) uint64 {
	var n uint64
	for _, e := range excluded {
		if !subnet.Overlaps(e) {
			continue
		}
		in := e
		if e.Bits() < subnet.Bits() {
			in = subnet
		}
		if !sizeKnown(in) {
			return ^uint64(0)
		}
		n += uint64(1) << hostBits(in)
		for _, s := range skip {
			if in.Contains(s) {
				n--
			}
		}
	}
	return n
}
