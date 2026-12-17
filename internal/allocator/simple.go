package allocator

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
)

// Simple is a small in-repo Allocator that scans linearly for a free address.
// It exists to prove the Allocator interface is swappable and as a starting
// point for a bitmap implementation; it is meant for small IPv4 pools.
type Simple struct {
	mu    sync.Mutex
	pools map[string]*simplePool
}

type simplePool struct {
	subnets  []netip.Prefix
	excluded []netip.Prefix
	used     map[netip.Addr]struct{}
}

// NewSimple returns an empty Simple allocator.
func NewSimple() *Simple { return &Simple{pools: map[string]*simplePool{}} }

var _ Allocator = (*Simple)(nil)

// CreatePool implements Allocator.
func (s *Simple) CreatePool(_ context.Context, network string, subnets, excluded []netip.Prefix) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pools[network]; ok {
		return fmt.Errorf("network %q: %w", network, ErrPoolExists)
	}
	p := &simplePool{excluded: minimalExcluded(excluded), used: map[netip.Addr]struct{}{}}
	for _, sn := range subnets {
		p.subnets = append(p.subnets, sn.Masked())
	}
	s.pools[network] = p
	return nil
}

// DeletePool implements Allocator.
func (s *Simple) DeletePool(_ context.Context, network string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pools, network)
	return nil
}

func (p *simplePool) usable(sn netip.Prefix, ip netip.Addr) bool {
	if isExcluded(p.excluded, ip) {
		return false
	}
	for _, o := range overheadAddrs(sn) {
		if o == ip {
			return false
		}
	}
	return true
}

// Allocate implements Allocator.
func (s *Simple) Allocate(_ context.Context, network string, subnet netip.Prefix) (netip.Addr, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pools[network]
	if !ok {
		return netip.Addr{}, fmt.Errorf("network %q: %w", network, ErrPoolNotFound)
	}
	subnet = subnet.Masked()
	found := false
	for _, sn := range p.subnets {
		found = found || sn == subnet
	}
	if !found {
		return netip.Addr{}, fmt.Errorf("subnet %s: %w", subnet, ErrOutOfRange)
	}
	for ip := subnet.Addr(); subnet.Contains(ip); ip = ip.Next() {
		if _, used := p.used[ip]; !used && p.usable(subnet, ip) {
			p.used[ip] = struct{}{}
			return ip, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("subnet %s: %w", subnet, ErrExhausted)
}

// AllocateSpecific implements Allocator.
func (s *Simple) AllocateSpecific(_ context.Context, network string, ip netip.Addr) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pools[network]
	if !ok {
		return fmt.Errorf("network %q: %w", network, ErrPoolNotFound)
	}
	for _, sn := range p.subnets {
		if !sn.Contains(ip) {
			continue
		}
		if !p.usable(sn, ip) {
			return fmt.Errorf("address %s: %w", ip, ErrAddressExcluded)
		}
		if _, used := p.used[ip]; used {
			return fmt.Errorf("address %s: %w", ip, ErrAddressInUse)
		}
		p.used[ip] = struct{}{}
		return nil
	}
	return fmt.Errorf("address %s: %w", ip, ErrOutOfRange)
}

// Release implements Allocator.
func (s *Simple) Release(_ context.Context, network string, ip netip.Addr) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.pools[network]; ok {
		delete(p.used, ip)
	}
	return nil
}

// Usage implements Allocator.
func (s *Simple) Usage(_ context.Context, network string) ([]Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pools[network]
	if !ok {
		return nil, fmt.Errorf("network %q: %w", network, ErrPoolNotFound)
	}
	var out []Usage
	for _, sn := range p.subnets {
		u := Usage{Subnet: sn}
		for ip := range p.used {
			if sn.Contains(ip) {
				u.Allocated++
			}
		}
		if sizeKnown(sn) {
			over := overheadAddrs(sn)
			reserved := uint64(len(over)) + excludedCount(sn, p.excluded, over)
			total := uint64(1) << hostBits(sn)
			if total > reserved+u.Allocated {
				u.Available = total - reserved - u.Allocated
			}
			u.AvailableKnown = true
		}
		out = append(out, u)
	}
	return out, nil
}
