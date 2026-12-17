package allocator

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"

	goipam "github.com/metal-stack/go-ipam"
)

// GoIPAM is an Allocator backed by github.com/metal-stack/go-ipam. Each network
// maps to a go-ipam namespace and each pool subnet to a prefix in it.
//
// go-ipam has no notion of hard exclusions, so they are enforced here. Excluded
// addresses that the engine hands out while scanning are "parked" (kept
// acquired, never reported as allocated) so that they are skipped for good.
type GoIPAM struct {
	mu    sync.Mutex
	ipam  goipam.Ipamer
	pools map[string]*goPool
}

type goPool struct {
	subnets  []*goSubnet
	excluded []netip.Prefix
}

type goSubnet struct {
	prefix    netip.Prefix
	capacity  uint64 // total addresses in the subnet as reported by the engine
	overhead  []netip.Addr
	allocated uint64
	parked    map[netip.Addr]struct{}
}

// NewGoIPAM returns an in-memory go-ipam backed allocator.
func NewGoIPAM(ctx context.Context) *GoIPAM {
	return &GoIPAM{ipam: goipam.New(ctx), pools: map[string]*goPool{}}
}

var _ Allocator = (*GoIPAM)(nil)

func nsCtx(ctx context.Context, network string) context.Context {
	return goipam.NewContextWithNamespace(ctx, network)
}

// CreatePool implements Allocator.
func (g *GoIPAM) CreatePool(ctx context.Context, network string, subnets, excluded []netip.Prefix) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.pools[network]; ok {
		return fmt.Errorf("network %q: %w", network, ErrPoolExists)
	}
	if err := g.ipam.CreateNamespace(ctx, network); err != nil {
		return fmt.Errorf("create namespace %q: %w", network, err)
	}
	p := &goPool{excluded: minimalExcluded(excluded)}
	nctx := nsCtx(ctx, network)
	for _, s := range subnets {
		s = s.Masked()
		gp, err := g.ipam.NewPrefix(nctx, s.String())
		if err != nil {
			_ = g.ipam.DeleteNamespace(ctx, network)
			return fmt.Errorf("create prefix %s: %w", s, err)
		}
		sub := &goSubnet{prefix: s, parked: map[netip.Addr]struct{}{}}
		u := gp.Usage()
		sub.capacity = u.AvailableIPs
		// The engine pre-acquires network/broadcast addresses; remember which.
		sub.overhead = overheadAddrs(s)
		p.subnets = append(p.subnets, sub)
	}
	g.pools[network] = p
	return nil
}

func overheadAddrs(s netip.Prefix) []netip.Addr {
	out := []netip.Addr{s.Addr()}
	if s.Addr().Is4() && hostBits(s) >= 2 && sizeKnown(s) {
		out = append(out, lastAddr(s))
	}
	return out
}

func lastAddr(s netip.Prefix) netip.Addr {
	b := s.Addr().AsSlice()
	for i := s.Bits(); i < len(b)*8; i++ {
		b[i/8] |= 1 << (7 - uint(i%8))
	}
	a, _ := netip.AddrFromSlice(b)
	return a
}

// DeletePool implements Allocator.
func (g *GoIPAM) DeletePool(ctx context.Context, network string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.pools[network]
	if !ok {
		return nil
	}
	delete(g.pools, network)
	nctx := nsCtx(ctx, network)
	for _, s := range p.subnets {
		if _, err := g.ipam.DeletePrefix(nctx, s.prefix.String()); err != nil && !errors.Is(err, goipam.ErrNotFound) {
			return fmt.Errorf("delete prefix %s: %w", s.prefix, err)
		}
	}
	if err := g.ipam.DeleteNamespace(ctx, network); err != nil {
		return fmt.Errorf("delete namespace %q: %w", network, err)
	}
	return nil
}

func (p *goPool) subnetFor(ip netip.Addr) *goSubnet {
	for _, s := range p.subnets {
		if s.prefix.Contains(ip) {
			return s
		}
	}
	return nil
}

// Allocate implements Allocator.
func (g *GoIPAM) Allocate(ctx context.Context, network string, subnet netip.Prefix) (netip.Addr, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.pools[network]
	if !ok {
		return netip.Addr{}, fmt.Errorf("network %q: %w", network, ErrPoolNotFound)
	}
	var sub *goSubnet
	for _, s := range p.subnets {
		if s.prefix == subnet.Masked() {
			sub = s
		}
	}
	if sub == nil {
		return netip.Addr{}, fmt.Errorf("subnet %s: %w", subnet, ErrOutOfRange)
	}
	nctx := nsCtx(ctx, network)
	for {
		ip, err := g.ipam.AcquireIP(nctx, sub.prefix.String())
		if err != nil {
			if errors.Is(err, goipam.ErrNoIPAvailable) {
				return netip.Addr{}, fmt.Errorf("subnet %s: %w", sub.prefix, ErrExhausted)
			}
			return netip.Addr{}, fmt.Errorf("acquire ip in %s: %w", sub.prefix, err)
		}
		if isExcluded(p.excluded, ip.IP) {
			sub.parked[ip.IP] = struct{}{}
			continue
		}
		sub.allocated++
		return ip.IP, nil
	}
}

// AllocateSpecific implements Allocator.
func (g *GoIPAM) AllocateSpecific(ctx context.Context, network string, ip netip.Addr) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.pools[network]
	if !ok {
		return fmt.Errorf("network %q: %w", network, ErrPoolNotFound)
	}
	sub := p.subnetFor(ip)
	if sub == nil {
		return fmt.Errorf("address %s: %w", ip, ErrOutOfRange)
	}
	if isExcluded(p.excluded, ip) {
		return fmt.Errorf("address %s: %w", ip, ErrAddressExcluded)
	}
	for _, o := range sub.overhead {
		if o == ip {
			return fmt.Errorf("address %s: %w", ip, ErrAddressExcluded)
		}
	}
	if _, err := g.ipam.AcquireSpecificIP(nsCtx(ctx, network), sub.prefix.String(), ip.String()); err != nil {
		if errors.Is(err, goipam.ErrAlreadyAllocated) {
			return fmt.Errorf("address %s: %w", ip, ErrAddressInUse)
		}
		return fmt.Errorf("acquire %s: %w", ip, err)
	}
	sub.allocated++
	return nil
}

// Release implements Allocator.
func (g *GoIPAM) Release(ctx context.Context, network string, ip netip.Addr) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.pools[network]
	if !ok {
		return nil
	}
	sub := p.subnetFor(ip)
	if sub == nil || isExcluded(p.excluded, ip) {
		return nil
	}
	for _, o := range sub.overhead {
		if o == ip {
			return nil
		}
	}
	err := g.ipam.ReleaseIPFromPrefix(nsCtx(ctx, network), sub.prefix.String(), ip.String())
	if err != nil {
		if errors.Is(err, goipam.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("release %s: %w", ip, err)
	}
	if sub.allocated > 0 {
		sub.allocated--
	}
	return nil
}

// Usage implements Allocator.
func (g *GoIPAM) Usage(_ context.Context, network string) ([]Usage, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.pools[network]
	if !ok {
		return nil, fmt.Errorf("network %q: %w", network, ErrPoolNotFound)
	}
	out := make([]Usage, 0, len(p.subnets))
	for _, s := range p.subnets {
		u := Usage{Subnet: s.prefix, Allocated: s.allocated}
		if sizeKnown(s.prefix) {
			reserved := uint64(len(s.overhead)) + excludedCount(s.prefix, p.excluded, s.overhead)
			if total := s.capacity; total > reserved+s.allocated {
				u.Available = total - reserved - s.allocated
			}
			u.AvailableKnown = true
		}
		out = append(out, u)
	}
	return out, nil
}
