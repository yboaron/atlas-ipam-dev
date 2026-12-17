package store

import (
	"context"
	"sort"
	"sync"
)

type refKey struct{ network, cluster, workload string }
type ipKey struct{ network, ip string }

// Memory is an in-memory Store, used by tests and for ephemeral runs.
type Memory struct {
	mu     sync.RWMutex
	pools  map[string]Pool
	allocs map[string]Allocation // by ID
	byRef  map[refKey]string
	byIP   map[ipKey]string
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory {
	return &Memory{
		pools:  map[string]Pool{},
		allocs: map[string]Allocation{},
		byRef:  map[refKey]string{},
		byIP:   map[ipKey]string{},
	}
}

var _ Store = (*Memory)(nil)

// ListPools implements Store.
func (m *Memory) ListPools(context.Context) ([]Pool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Pool, 0, len(m.pools))
	for _, p := range m.pools {
		out = append(out, clonePool(p))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Network < out[j].Network })
	return out, nil
}

// GetPool implements Store.
func (m *Memory) GetPool(_ context.Context, network string) (Pool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.pools[network]
	if !ok {
		return Pool{}, ErrNotFound
	}
	return clonePool(p), nil
}

// SavePool implements Store.
func (m *Memory) SavePool(_ context.Context, p Pool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pools[p.Network] = clonePool(p)
	return nil
}

// DeletePool implements Store.
func (m *Memory) DeletePool(_ context.Context, network string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pools, network)
	return nil
}

func (m *Memory) get(id string) Allocation { return cloneAllocation(m.allocs[id]) }

// GetAllocationByRef implements Store.
func (m *Memory) GetAllocationByRef(_ context.Context, network, cluster, workloadID string) (Allocation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.byRef[refKey{network, cluster, workloadID}]
	if !ok {
		return Allocation{}, ErrNotFound
	}
	return m.get(id), nil
}

// FindAllocationByIP implements Store.
func (m *Memory) FindAllocationByIP(_ context.Context, network, ip string) (Allocation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.byIP[ipKey{network, ip}]
	if !ok {
		return Allocation{}, ErrNotFound
	}
	return m.get(id), nil
}

// FindAllocationsByOwner implements Store.
func (m *Memory) FindAllocationsByOwner(_ context.Context, network, owner string) ([]Allocation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Allocation
	for _, a := range m.allocs {
		if a.Network == network && a.Owner == owner && owner != "" {
			out = append(out, cloneAllocation(a))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *Memory) clusterAllocs(network, cluster string) []Allocation {
	type item struct {
		w string
		a Allocation
	}
	var items []item
	for _, a := range m.allocs {
		if a.Network != network {
			continue
		}
		for _, r := range a.References {
			if r.Cluster == cluster {
				items = append(items, item{r.WorkloadID, cloneAllocation(a)})
			}
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].w < items[j].w })
	out := make([]Allocation, len(items))
	for i, it := range items {
		out[i] = it.a
	}
	return out
}

// ListAllocationsByCluster implements Store.
func (m *Memory) ListAllocationsByCluster(_ context.Context, network, cluster, after string, limit int) ([]Allocation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Allocation
	for _, a := range m.clusterAllocs(network, cluster) {
		w := workloadOf(a, cluster)
		if after != "" && w <= after {
			continue
		}
		out = append(out, a)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func workloadOf(a Allocation, cluster string) string {
	for _, r := range a.References {
		if r.Cluster == cluster {
			return r.WorkloadID
		}
	}
	return ""
}

// CountAllocationsByCluster implements Store.
func (m *Memory) CountAllocationsByCluster(_ context.Context, network, cluster string) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.clusterAllocs(network, cluster)), nil
}

// ListAllocations implements Store.
func (m *Memory) ListAllocations(_ context.Context, network string) ([]Allocation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Allocation
	for _, a := range m.allocs {
		if a.Network == network {
			out = append(out, cloneAllocation(a))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// SaveAllocation implements Store.
func (m *Memory) SaveAllocation(_ context.Context, a Allocation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ip := range a.IPs {
		if id, ok := m.byIP[ipKey{a.Network, ip}]; ok && id != a.ID {
			return ErrConflict
		}
	}
	for _, r := range a.References {
		if id, ok := m.byRef[refKey{a.Network, r.Cluster, r.WorkloadID}]; ok && id != a.ID {
			return ErrConflict
		}
	}
	m.unindex(a.ID)
	a = cloneAllocation(a)
	m.allocs[a.ID] = a
	for _, ip := range a.IPs {
		m.byIP[ipKey{a.Network, ip}] = a.ID
	}
	for _, r := range a.References {
		m.byRef[refKey{a.Network, r.Cluster, r.WorkloadID}] = a.ID
	}
	return nil
}

func (m *Memory) unindex(id string) {
	old, ok := m.allocs[id]
	if !ok {
		return
	}
	for _, ip := range old.IPs {
		delete(m.byIP, ipKey{old.Network, ip})
	}
	for _, r := range old.References {
		delete(m.byRef, refKey{old.Network, r.Cluster, r.WorkloadID})
	}
	delete(m.allocs, id)
}

// DeleteAllocation implements Store.
func (m *Memory) DeleteAllocation(_ context.Context, _, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unindex(id)
	return nil
}

// Close implements Store.
func (m *Memory) Close() error { return nil }
