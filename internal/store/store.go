// Package store defines persistence of pool registrations and allocation
// metadata. It is deliberately independent of the allocator engine and of the
// HTTP API: it only knows its own plain data types.
//
// Implementations must be safe for concurrent use. Cross-method atomicity
// (read-modify-write) is the caller's responsibility; the store itself
// guarantees per-call atomicity and uniqueness of (network, ip) and of
// (network, cluster, workload_id).
package store

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrNotFound is returned when the requested record does not exist.
	ErrNotFound = errors.New("store: not found")
	// ErrConflict is returned when a save would violate a uniqueness rule,
	// i.e. an IP or a (cluster, workload_id) reference is already held by a
	// different allocation.
	ErrConflict = errors.New("store: conflict")
)

// Pool is the registration of a network: the shared address space plus the set
// of clusters that registered it.
type Pool struct {
	Network        string
	Subnets        []string // CIDRs, one per address family
	ExcludeIPs     []string
	ExcludeSubnets []string // CIDRs
	Clusters       []string
}

// Reference is one holder of an allocation.
type Reference struct {
	Cluster     string
	WorkloadID  string
	AllocatedAt time.Time
}

// Allocation is one set of addresses (one per family) and its holders.
type Allocation struct {
	ID         string
	Network    string
	Owner      string
	IPs        []string // bare addresses
	References []Reference
}

// Store persists pools and allocations.
type Store interface {
	ListPools(ctx context.Context) ([]Pool, error)
	// GetPool returns ErrNotFound for an unknown network.
	GetPool(ctx context.Context, network string) (Pool, error)
	SavePool(ctx context.Context, p Pool) error
	// DeletePool removes the pool; unknown pools are a no-op.
	DeletePool(ctx context.Context, network string) error

	// GetAllocationByRef finds the allocation referenced by
	// (network, cluster, workloadID); ErrNotFound if none.
	GetAllocationByRef(ctx context.Context, network, cluster, workloadID string) (Allocation, error)
	// FindAllocationByIP returns the allocation holding ip; ErrNotFound if none.
	FindAllocationByIP(ctx context.Context, network, ip string) (Allocation, error)
	// FindAllocationsByOwner returns allocations of owner ordered by ID.
	FindAllocationsByOwner(ctx context.Context, network, owner string) ([]Allocation, error)
	// ListAllocationsByCluster returns up to limit allocations referenced by
	// cluster, ordered by that cluster's workload_id, strictly after the
	// workload id "after" (empty means from the start).
	ListAllocationsByCluster(ctx context.Context, network, cluster, after string, limit int) ([]Allocation, error)
	// CountAllocationsByCluster counts allocations referenced by cluster.
	CountAllocationsByCluster(ctx context.Context, network, cluster string) (int, error)
	// ListAllocations returns every allocation of network (used at startup to
	// rebuild allocator state).
	ListAllocations(ctx context.Context, network string) ([]Allocation, error)
	// SaveAllocation upserts by ID, replacing IPs and references.
	SaveAllocation(ctx context.Context, a Allocation) error
	// DeleteAllocation removes the allocation; unknown ids are a no-op.
	DeleteAllocation(ctx context.Context, network, id string) error
	Close() error
}

func clonePool(p Pool) Pool {
	p.Subnets = append([]string(nil), p.Subnets...)
	p.ExcludeIPs = append([]string(nil), p.ExcludeIPs...)
	p.ExcludeSubnets = append([]string(nil), p.ExcludeSubnets...)
	p.Clusters = append([]string(nil), p.Clusters...)
	return p
}

func cloneAllocation(a Allocation) Allocation {
	a.IPs = append([]string(nil), a.IPs...)
	a.References = append([]Reference(nil), a.References...)
	return a
}
