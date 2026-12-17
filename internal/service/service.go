// Package service implements the IPAM business rules (register, allocate,
// release, list, status) on top of an allocator.Allocator and a store.Store.
//
// It owns the translation between the two: the store is the source of truth
// and the allocator is a derived cache that is rebuilt from the store at
// startup. All mutating operations are serialised by a single mutex, so a
// check-then-act race can never hand one IP to two workloads.
//
// The package exposes its own plain types and error kinds; the HTTP layer maps
// them to wire representations.
package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/yboaron/atlas-ipam-dev/internal/allocator"
	"github.com/yboaron/atlas-ipam-dev/internal/store"
)

// Error kinds. Returned errors wrap exactly one of these.
var (
	ErrInvalid   = errors.New("invalid request")         // 400
	ErrNotFound  = errors.New("not found")               // 404
	ErrConflict  = errors.New("conflict")                // 409, terminal
	ErrNotEmpty  = errors.New("allocations still exist") // 409, retriable
	ErrExhausted = errors.New("pool exhausted")          // 503, retriable
	ErrNotReady  = errors.New("service not ready")       // 503, retriable
	ErrMaxRefs   = fmt.Errorf("%w: reference cap reached", ErrConflict)
)

// MaxReferences is the cap on holders of one allocation.
const MaxReferences = 2

// RegisterInput is a pool registration.
type RegisterInput struct {
	Network, Cluster string
	Subnets          []string
	ExcludeIPs       []string
	ExcludeSubnets   []string
}

// AllocateInput is an allocation request.
type AllocateInput struct {
	Network, Cluster, WorkloadID string
	Owner                        string
	RequestedIPs                 []string
	Metadata                     map[string]string // accepted, never used for decisions
}

// Reference is one holder of an allocation.
type Reference struct {
	Cluster     string
	WorkloadID  string
	AllocatedAt time.Time
}

// Allocation is the calling cluster's view of an allocation.
type Allocation struct {
	WorkloadID string
	Network    string
	Owner      string
	IPs        []string // CIDR notation
	References []Reference
}

// Page is one page of a listing.
type Page struct {
	Items    []Allocation
	Continue string
}

// FamilyUsage is usage of one address family.
type FamilyUsage struct {
	Allocated uint64
	Available *uint64 // nil when unknown
}

// PoolStatus is the aggregate of one network pool.
type PoolStatus struct {
	Subnets []string
	Usage   map[string]FamilyUsage // "IPv4" / "IPv6"
}

// Status is the server-wide status.
type Status struct {
	Ready bool
	Pools map[string]PoolStatus
}

// Service implements the IPAM rules.
type Service struct {
	alloc allocator.Allocator
	store store.Store
	now   func() time.Time
	newID func() string

	mu sync.Mutex
}

// Option customises a Service.
type Option func(*Service)

// WithClock overrides the time source (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds a Service and rebuilds allocator state from the store.
func New(ctx context.Context, a allocator.Allocator, st store.Store, opts ...Option) (*Service, error) {
	s := &Service{alloc: a, store: st, now: time.Now, newID: randomID}
	for _, o := range opts {
		o(s)
	}
	if err := s.rebuild(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func randomID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	return hex.EncodeToString(b)
}

func (s *Service) rebuild(ctx context.Context) error {
	pools, err := s.store.ListPools(ctx)
	if err != nil {
		return fmt.Errorf("rebuild: list pools: %w", err)
	}
	for _, p := range pools {
		subnets, excluded, err := parsePool(p)
		if err != nil {
			return fmt.Errorf("rebuild: pool %q: %w", p.Network, err)
		}
		if err := s.alloc.CreatePool(ctx, p.Network, subnets, excluded); err != nil {
			return fmt.Errorf("rebuild: create pool %q: %w", p.Network, err)
		}
		allocs, err := s.store.ListAllocations(ctx, p.Network)
		if err != nil {
			return fmt.Errorf("rebuild: list allocations of %q: %w", p.Network, err)
		}
		for _, a := range allocs {
			for _, ip := range a.IPs {
				addr, err := netip.ParseAddr(ip)
				if err != nil {
					return fmt.Errorf("rebuild: allocation %s: %w", a.ID, err)
				}
				if err := s.alloc.AllocateSpecific(ctx, p.Network, addr); err != nil {
					return fmt.Errorf("rebuild: re-acquire %s in %q: %w", ip, p.Network, err)
				}
			}
		}
	}
	return nil
}

func parsePool(p store.Pool) (subnets, excluded []netip.Prefix, err error) {
	for _, c := range p.Subnets {
		pf, err := netip.ParsePrefix(c)
		if err != nil {
			return nil, nil, err
		}
		subnets = append(subnets, pf)
	}
	for _, c := range p.ExcludeSubnets {
		pf, err := netip.ParsePrefix(c)
		if err != nil {
			return nil, nil, err
		}
		excluded = append(excluded, pf)
	}
	for _, c := range p.ExcludeIPs {
		a, err := netip.ParseAddr(c)
		if err != nil {
			return nil, nil, err
		}
		excluded = append(excluded, netip.PrefixFrom(a, a.BitLen()))
	}
	return subnets, excluded, nil
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func conflict(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrConflict, fmt.Sprintf(format, args...))
}

func notFound(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrNotFound, fmt.Sprintf(format, args...))
}

func internal(what string, err error) error { return fmt.Errorf("%s: %w", what, err) }

// canonical validates and normalises a registration.
func canonical(in RegisterInput) (store.Pool, error) {
	if len(in.Subnets) == 0 {
		return store.Pool{}, invalid("subnets must contain at least one CIDR")
	}
	if len(in.Subnets) > 2 {
		return store.Pool{}, invalid("subnets must contain at most one CIDR per address family")
	}
	var subnets []netip.Prefix
	fam := map[bool]bool{}
	for _, c := range in.Subnets {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return store.Pool{}, invalid("subnet %q: %v", c, err)
		}
		p = p.Masked()
		maxBits := 30
		if p.Addr().Is6() {
			maxBits = 126
		}
		if p.Bits() > maxBits || p.Bits() == 0 {
			return store.Pool{}, invalid("subnet %q: prefix length must be between 1 and %d", c, maxBits)
		}
		if p.Addr().Is4In6() {
			return store.Pool{}, invalid("subnet %q: IPv4-mapped IPv6 not supported", c)
		}
		if fam[p.Addr().Is4()] {
			return store.Pool{}, invalid("subnets must contain at most one CIDR per address family")
		}
		fam[p.Addr().Is4()] = true
		subnets = append(subnets, p)
	}
	within := func(a netip.Addr) bool {
		for _, s := range subnets {
			if s.Contains(a) {
				return true
			}
		}
		return false
	}
	var ips, subs []string
	for _, c := range in.ExcludeIPs {
		a, err := netip.ParseAddr(c)
		if err != nil {
			return store.Pool{}, invalid("exclude_ips %q: %v", c, err)
		}
		if !within(a) {
			return store.Pool{}, invalid("exclude_ips %q is outside subnets", c)
		}
		ips = append(ips, a.String())
	}
	for _, c := range in.ExcludeSubnets {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return store.Pool{}, invalid("exclude_subnets %q: %v", c, err)
		}
		p = p.Masked()
		ok := false
		for _, s := range subnets {
			ok = ok || (s.Contains(p.Addr()) && p.Bits() >= s.Bits())
		}
		if !ok {
			return store.Pool{}, invalid("exclude_subnets %q is not within subnets", c)
		}
		subs = append(subs, p.String())
	}
	var sn []string
	for _, p := range subnets {
		sn = append(sn, p.String())
	}
	norm := func(l []string) []string {
		sort.Strings(l)
		return slices.Compact(l)
	}
	return store.Pool{Network: in.Network, Subnets: norm(sn), ExcludeIPs: norm(ips), ExcludeSubnets: norm(subs)}, nil
}

func samePool(a, b store.Pool) bool {
	return slices.Equal(a.Subnets, b.Subnets) && slices.Equal(a.ExcludeIPs, b.ExcludeIPs) && slices.Equal(a.ExcludeSubnets, b.ExcludeSubnets)
}

// Register creates the pool or confirms an identical registration.
func (s *Service) Register(ctx context.Context, in RegisterInput) error {
	if in.Cluster == "" || in.Network == "" {
		return invalid("network and cluster are required")
	}
	want, err := canonical(in)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	have, err := s.store.GetPool(ctx, in.Network)
	switch {
	case errors.Is(err, store.ErrNotFound):
		subnets, excluded, perr := parsePool(want)
		if perr != nil {
			return internal("parse pool", perr)
		}
		if err := s.alloc.CreatePool(ctx, in.Network, subnets, excluded); err != nil {
			return internal("create pool", err)
		}
		want.Clusters = []string{in.Cluster}
		if err := s.store.SavePool(ctx, want); err != nil {
			_ = s.alloc.DeletePool(ctx, in.Network)
			return internal("save pool", err)
		}
		return nil
	case err != nil:
		return internal("get pool", err)
	}
	if !samePool(have, want) {
		return conflict("network %q is already registered with different subnets or exclusions", in.Network)
	}
	if slices.Contains(have.Clusters, in.Cluster) {
		return nil
	}
	have.Clusters = append(have.Clusters, in.Cluster)
	sort.Strings(have.Clusters)
	if err := s.store.SavePool(ctx, have); err != nil {
		return internal("save pool", err)
	}
	return nil
}

// Deregister removes the cluster's participation. It returns ErrNotEmpty while
// the cluster still holds allocations.
func (s *Service) Deregister(ctx context.Context, network, cluster string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.store.GetPool(ctx, network)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return internal("get pool", err)
	}
	if !slices.Contains(p.Clusters, cluster) {
		return nil
	}
	n, err := s.store.CountAllocationsByCluster(ctx, network, cluster)
	if err != nil {
		return internal("count allocations", err)
	}
	if n > 0 {
		return fmt.Errorf("%w: %d allocation(s) remain for cluster %q on network %q", ErrNotEmpty, n, cluster, network)
	}
	p.Clusters = slices.DeleteFunc(p.Clusters, func(c string) bool { return c == cluster })
	if len(p.Clusters) > 0 {
		if err := s.store.SavePool(ctx, p); err != nil {
			return internal("save pool", err)
		}
		return nil
	}
	if err := s.store.DeletePool(ctx, network); err != nil {
		return internal("delete pool", err)
	}
	if err := s.alloc.DeletePool(ctx, network); err != nil {
		return internal("delete allocator pool", err)
	}
	return nil
}

func (s *Service) registeredPool(ctx context.Context, network, cluster string) (store.Pool, error) {
	p, err := s.store.GetPool(ctx, network)
	if errors.Is(err, store.ErrNotFound) {
		return store.Pool{}, notFound("network %q is not registered", network)
	}
	if err != nil {
		return store.Pool{}, internal("get pool", err)
	}
	if !slices.Contains(p.Clusters, cluster) {
		return store.Pool{}, notFound("network %q is not registered for cluster %q", network, cluster)
	}
	return p, nil
}

// view renders the calling cluster's view of a. Only the caller's own
// reference is ever included.
func view(pool store.Pool, a store.Allocation, cluster string) Allocation {
	out := Allocation{Network: a.Network, Owner: a.Owner}
	for _, ip := range a.IPs {
		out.IPs = append(out.IPs, withMask(pool, ip))
	}
	for _, r := range a.References {
		if r.Cluster == cluster {
			out.WorkloadID = r.WorkloadID
			out.References = append(out.References, Reference{Cluster: r.Cluster, WorkloadID: r.WorkloadID, AllocatedAt: r.AllocatedAt})
		}
	}
	return out
}

func withMask(pool store.Pool, ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	for _, c := range pool.Subnets {
		if p, err := netip.ParsePrefix(c); err == nil && p.Contains(a) {
			return netip.PrefixFrom(a, p.Bits()).String()
		}
	}
	return ip
}

// Allocate returns the allocation and whether it was newly created.
func (s *Service) Allocate(ctx context.Context, in AllocateInput) (Allocation, bool, error) {
	if in.WorkloadID == "" {
		return Allocation{}, false, invalid("workload_id is required")
	}
	requested, err := parseRequested(in.RequestedIPs)
	if err != nil {
		return Allocation{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pool, err := s.registeredPool(ctx, in.Network, in.Cluster)
	if err != nil {
		return Allocation{}, false, err
	}
	// Idempotency on (network, cluster, workload_id).
	existing, err := s.store.GetAllocationByRef(ctx, in.Network, in.Cluster, in.WorkloadID)
	if err == nil {
		return view(pool, existing, in.Cluster), false, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return Allocation{}, false, internal("lookup allocation", err)
	}
	switch {
	case len(requested) > 0:
		return s.allocateRequested(ctx, pool, in, requested)
	case in.Owner != "":
		if a, ok, err := s.reclaimByOwner(ctx, pool, in); err != nil || ok {
			return a, false, err
		}
	}
	return s.allocateNext(ctx, pool, in)
}

func parseRequested(in []string) ([]netip.Addr, error) {
	var out []netip.Addr
	fam := map[bool]bool{}
	for _, c := range in {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return nil, invalid("requested_ips %q: %v", c, err)
		}
		a := p.Addr()
		if fam[a.Is4()] {
			return nil, invalid("requested_ips must contain at most one address per family")
		}
		fam[a.Is4()] = true
		out = append(out, a)
	}
	return out, nil
}

func (s *Service) reclaimByOwner(ctx context.Context, pool store.Pool, in AllocateInput) (Allocation, bool, error) {
	owned, err := s.store.FindAllocationsByOwner(ctx, in.Network, in.Owner)
	if err != nil {
		return Allocation{}, false, internal("lookup owner", err)
	}
	for _, a := range owned {
		for i, r := range a.References {
			if r.Cluster == in.Cluster {
				a.References[i].WorkloadID = in.WorkloadID
				if err := s.store.SaveAllocation(ctx, a); err != nil {
					return Allocation{}, false, internal("save allocation", err)
				}
				return view(pool, a, in.Cluster), true, nil
			}
		}
	}
	return Allocation{}, false, nil
}

func (s *Service) allocateRequested(ctx context.Context, pool store.Pool, in AllocateInput, addrs []netip.Addr) (Allocation, bool, error) {
	subnets, excluded, err := parsePool(pool)
	if err != nil {
		return Allocation{}, false, internal("parse pool", err)
	}
	for _, a := range addrs {
		if !slices.ContainsFunc(subnets, func(p netip.Prefix) bool { return p.Contains(a) }) {
			return Allocation{}, false, conflict("requested IP %s is outside the pool subnets", a)
		}
		if slices.ContainsFunc(excluded, func(p netip.Prefix) bool { return p.Contains(a) }) {
			return Allocation{}, false, conflict("requested IP %s is excluded", a)
		}
	}
	var holder *store.Allocation
	held := 0
	for _, a := range addrs {
		h, err := s.store.FindAllocationByIP(ctx, in.Network, a.String())
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return Allocation{}, false, internal("lookup ip", err)
		}
		held++
		if holder != nil && holder.ID != h.ID {
			return Allocation{}, false, conflict("requested IPs are held by different allocations")
		}
		holder = &h
	}
	if holder == nil {
		return s.createAllocation(ctx, pool, in, func() ([]netip.Addr, error) { return s.acquireSpecific(ctx, in.Network, addrs) })
	}
	if held != len(addrs) {
		return Allocation{}, false, conflict("some requested IPs are held and others are free")
	}
	if in.Owner == "" || holder.Owner != in.Owner {
		return Allocation{}, false, conflict("requested IP is held by a different owner")
	}
	// Same-cluster reclaim, or cross-cluster co-hold.
	for i, r := range holder.References {
		if r.Cluster == in.Cluster {
			holder.References[i].WorkloadID = in.WorkloadID
			if err := s.store.SaveAllocation(ctx, *holder); err != nil {
				return Allocation{}, false, internal("save allocation", err)
			}
			return view(pool, *holder, in.Cluster), false, nil
		}
	}
	if len(holder.References) >= MaxReferences {
		return Allocation{}, false, fmt.Errorf("%w: allocation already has %d references", ErrMaxRefs, MaxReferences)
	}
	holder.References = append(holder.References, store.Reference{Cluster: in.Cluster, WorkloadID: in.WorkloadID, AllocatedAt: s.now().UTC()})
	if err := s.store.SaveAllocation(ctx, *holder); err != nil {
		return Allocation{}, false, internal("save allocation", err)
	}
	return view(pool, *holder, in.Cluster), false, nil
}

func (s *Service) acquireSpecific(ctx context.Context, network string, addrs []netip.Addr) ([]netip.Addr, error) {
	var done []netip.Addr
	for _, a := range addrs {
		if err := s.alloc.AllocateSpecific(ctx, network, a); err != nil {
			s.releaseAll(ctx, network, done)
			switch {
			case errors.Is(err, allocator.ErrAddressInUse), errors.Is(err, allocator.ErrAddressExcluded), errors.Is(err, allocator.ErrOutOfRange):
				return nil, conflict("requested IP %s is not available: %v", a, err)
			}
			return nil, internal("allocate specific", err)
		}
		done = append(done, a)
	}
	return done, nil
}

func (s *Service) releaseAll(ctx context.Context, network string, addrs []netip.Addr) {
	for _, a := range addrs {
		_ = s.alloc.Release(ctx, network, a)
	}
}

func (s *Service) allocateNext(ctx context.Context, pool store.Pool, in AllocateInput) (Allocation, bool, error) {
	subnets, _, err := parsePool(pool)
	if err != nil {
		return Allocation{}, false, internal("parse pool", err)
	}
	return s.createAllocation(ctx, pool, in, func() ([]netip.Addr, error) {
		var done []netip.Addr
		for _, sn := range subnets {
			a, err := s.alloc.Allocate(ctx, in.Network, sn)
			if err != nil {
				s.releaseAll(ctx, in.Network, done)
				if errors.Is(err, allocator.ErrExhausted) {
					return nil, fmt.Errorf("%w: no free address in %s", ErrExhausted, sn)
				}
				return nil, internal("allocate", err)
			}
			done = append(done, a)
		}
		return done, nil
	})
}

func (s *Service) createAllocation(ctx context.Context, pool store.Pool, in AllocateInput, acquire func() ([]netip.Addr, error)) (Allocation, bool, error) {
	addrs, err := acquire()
	if err != nil {
		return Allocation{}, false, err
	}
	a := store.Allocation{
		ID: s.newID(), Network: in.Network, Owner: in.Owner,
		References: []store.Reference{{Cluster: in.Cluster, WorkloadID: in.WorkloadID, AllocatedAt: s.now().UTC()}},
	}
	for _, ad := range addrs {
		a.IPs = append(a.IPs, ad.String())
	}
	if err := s.store.SaveAllocation(ctx, a); err != nil {
		s.releaseAll(ctx, in.Network, addrs)
		if errors.Is(err, store.ErrConflict) {
			return Allocation{}, false, conflict("allocation conflicts with existing state: %v", err)
		}
		return Allocation{}, false, internal("save allocation", err)
	}
	return view(pool, a, in.Cluster), true, nil
}

// Release removes the cluster's reference; the IPs are freed with the last one.
// Releasing an unknown reference is a successful no-op.
func (s *Service) Release(ctx context.Context, network, cluster, workloadID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.store.GetAllocationByRef(ctx, network, cluster, workloadID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return internal("lookup allocation", err)
	}
	a.References = slices.DeleteFunc(a.References, func(r store.Reference) bool {
		return r.Cluster == cluster && r.WorkloadID == workloadID
	})
	if len(a.References) > 0 {
		if err := s.store.SaveAllocation(ctx, a); err != nil {
			return internal("save allocation", err)
		}
		return nil
	}
	if err := s.store.DeleteAllocation(ctx, network, a.ID); err != nil {
		return internal("delete allocation", err)
	}
	for _, ip := range a.IPs {
		addr, perr := netip.ParseAddr(ip)
		if perr != nil {
			return internal("parse ip", perr)
		}
		if err := s.alloc.Release(ctx, network, addr); err != nil {
			return internal("release ip", err)
		}
	}
	return nil
}

// DefaultPageSize and MaxPageSize bound list pages.
const (
	DefaultPageSize = 100
	MaxPageSize     = 1000
)

// List returns one page of the cluster's allocations. after is the workload id
// the previous page ended with (decoded from the opaque token by the caller of
// this package); limit <= 0 selects DefaultPageSize. The returned Continue is
// the workload id to pass as after, or empty on the last page.
func (s *Service) List(ctx context.Context, network, cluster, after string, limit int) (Page, error) {
	if limit <= 0 {
		limit = DefaultPageSize
	}
	limit = min(limit, MaxPageSize)
	s.mu.Lock()
	defer s.mu.Unlock()
	pool, err := s.registeredPool(ctx, network, cluster)
	if err != nil {
		return Page{}, err
	}
	rows, err := s.store.ListAllocationsByCluster(ctx, network, cluster, after, limit+1)
	if err != nil {
		return Page{}, internal("list allocations", err)
	}
	page := Page{Items: []Allocation{}}
	for i, a := range rows {
		if i == limit {
			page.Continue = page.Items[len(page.Items)-1].WorkloadID
			break
		}
		page.Items = append(page.Items, view(pool, a, cluster))
	}
	return page, nil
}

// Ready reports whether the service accepts allocations.
func (s *Service) Ready() bool { return true }

// Status reports readiness and per-pool aggregates.
func (s *Service) Status(ctx context.Context) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pools, err := s.store.ListPools(ctx)
	if err != nil {
		return Status{}, internal("list pools", err)
	}
	st := Status{Ready: s.Ready(), Pools: map[string]PoolStatus{}}
	for _, p := range pools {
		usage, err := s.alloc.Usage(ctx, p.Network)
		if err != nil {
			return Status{}, internal("usage", err)
		}
		ps := PoolStatus{Subnets: p.Subnets, Usage: map[string]FamilyUsage{}}
		for _, u := range usage {
			fam := "IPv6"
			if u.Subnet.Addr().Is4() {
				fam = "IPv4"
			}
			fu := FamilyUsage{Allocated: u.Allocated}
			if u.AvailableKnown {
				v := u.Available
				fu.Available = &v
			}
			ps.Usage[fam] = fu
		}
		st.Pools[p.Network] = ps
	}
	return st, nil
}
