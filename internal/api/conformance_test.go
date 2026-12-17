package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yboaron/atlas-ipam-dev/internal/allocator"
	"github.com/yboaron/atlas-ipam-dev/internal/api"
	"github.com/yboaron/atlas-ipam-dev/internal/auth"
	"github.com/yboaron/atlas-ipam-dev/internal/service"
	"github.com/yboaron/atlas-ipam-dev/internal/store"
)

type stack struct {
	name string
	mk   func(t *testing.T) (allocator.Allocator, store.Store)
}

var stacks = []stack{
	{"goipam+memory", func(t *testing.T) (allocator.Allocator, store.Store) {
		return allocator.NewGoIPAM(context.Background()), store.NewMemory()
	}},
	{"simple+sqlite", func(t *testing.T) (allocator.Allocator, store.Store) {
		s, err := store.OpenSQLite(filepath.Join(t.TempDir(), "t.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return allocator.NewSimple(), s
	}},
}

type env struct {
	t   *testing.T
	srv *httptest.Server
}

func newEnv(t *testing.T, st stack) *env {
	t.Helper()
	a, s := st.mk(t)
	svc, err := service.New(context.Background(), a, s)
	if err != nil {
		t.Fatal(err)
	}
	h, err := api.NewHandler(api.Config{Backend: svc, Auth: auth.Header{}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv}
}

// do performs a request as the given identity (empty = no identity header).
func (e *env) do(method, path, identity string, body any) (*http.Response, []byte) {
	e.t.Helper()
	var rd io.Reader
	if s, ok := body.(string); ok {
		rd = strings.NewReader(s)
	} else if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if identity != "" {
		req.Header.Set(auth.DefaultHeader, identity)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func cpath(network, cluster string) string {
	return fmt.Sprintf("/v1/networks/%s/clusters/%s", network, cluster)
}

type wireAlloc struct {
	WorkloadID string   `json:"workload_id"`
	Network    string   `json:"network"`
	IPs        []string `json:"ips"`
	Owner      string   `json:"owner"`
	References []struct {
		WorkloadID  string `json:"workload_id"`
		Cluster     string `json:"cluster"`
		AllocatedAt string `json:"allocated_at"`
	} `json:"references"`
}

func (e *env) register(network, cluster string, body any) *http.Response {
	e.t.Helper()
	r, _ := e.do(http.MethodPut, cpath(network, cluster), cluster, body)
	return r
}

func (e *env) mustRegister(network, cluster string, body any) {
	e.t.Helper()
	if r := e.register(network, cluster, body); r.StatusCode != 204 {
		e.t.Fatalf("register %s/%s: %d", network, cluster, r.StatusCode)
	}
}

func (e *env) allocate(network, cluster string, body any) (*http.Response, wireAlloc, []byte) {
	e.t.Helper()
	r, b := e.do(http.MethodPost, cpath(network, cluster)+"/allocations", cluster, body)
	var a wireAlloc
	if r.StatusCode == 200 || r.StatusCode == 201 {
		if err := json.Unmarshal(b, &a); err != nil {
			e.t.Fatalf("decode allocation: %v: %s", err, b)
		}
	}
	return r, a, b
}

func (e *env) release(network, cluster, workload string) *http.Response {
	e.t.Helper()
	r, _ := e.do(http.MethodDelete, cpath(network, cluster)+"/allocations/"+url.PathEscape(workload), cluster, nil)
	return r
}

func bareIP(cidr string) string { return strings.SplitN(cidr, "/", 2)[0] }

// assertProblem checks the RFC 9457 problem document and returns it.
func assertProblem(t *testing.T, r *http.Response, body []byte, wantStatus int) map[string]any {
	t.Helper()
	if r.StatusCode != wantStatus {
		t.Fatalf("status = %d, want %d (%s)", r.StatusCode, wantStatus, body)
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type = %q, want application/problem+json", ct)
	}
	var p map[string]any
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("problem body is not JSON: %v", err)
	}
	for _, f := range []string{"type", "title", "status"} {
		if _, ok := p[f]; !ok {
			t.Fatalf("problem missing required field %q: %s", f, body)
		}
	}
	if s, ok := p["type"].(string); !ok || s == "" {
		t.Fatalf("problem.type must be a non-empty string")
	}
	if s, ok := p["title"].(string); !ok || s == "" {
		t.Fatalf("problem.title must be a non-empty string")
	}
	if int(p["status"].(float64)) != wantStatus {
		t.Fatalf("problem.status = %v, want %d", p["status"], wantStatus)
	}
	return p
}

func eachStack(t *testing.T, f func(t *testing.T, e *env)) {
	for _, st := range stacks {
		t.Run(st.name, func(t *testing.T) { f(t, newEnv(t, st)) })
	}
}

var reg24 = map[string]any{"subnets": []string{"10.50.0.0/24"}}

func TestRegisterIdempotencyAndMismatch(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		body := map[string]any{"subnets": []string{"10.50.0.0/24"}, "exclude_ips": []string{"10.50.0.1"}, "exclude_subnets": []string{"10.50.0.240/28"}}
		if r := e.register("net1", "east", body); r.StatusCode != 204 {
			t.Fatalf("first register = %d", r.StatusCode)
		}
		if r := e.register("net1", "east", body); r.StatusCode != 204 {
			t.Fatalf("identical re-register = %d, want 204", r.StatusCode)
		}
		// another cluster with identical spec (different ordering) is fine
		if r := e.register("net1", "west", body); r.StatusCode != 204 {
			t.Fatalf("second cluster identical register = %d, want 204", r.StatusCode)
		}
		for name, bad := range map[string]map[string]any{
			"subnets":         {"subnets": []string{"10.51.0.0/24"}},
			"exclude_ips":     {"subnets": []string{"10.50.0.0/24"}, "exclude_ips": []string{"10.50.0.2"}, "exclude_subnets": []string{"10.50.0.240/28"}},
			"exclude_subnets": {"subnets": []string{"10.50.0.0/24"}, "exclude_ips": []string{"10.50.0.1"}},
		} {
			r, b := e.do(http.MethodPut, cpath("net1", "east"), "east", bad)
			t.Run("mismatch "+name, func(t *testing.T) { assertProblem(t, r, b, 409) })
		}
	})
}

func TestRegisterValidation(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		for name, body := range map[string]any{
			"bad json":        "{not json",
			"missing subnets": map[string]any{},
			"bad cidr":        map[string]any{"subnets": []string{"nope"}},
			"two v4":          map[string]any{"subnets": []string{"10.0.0.0/24", "10.1.0.0/24"}},
			"exclude outside": map[string]any{"subnets": []string{"10.0.0.0/24"}, "exclude_ips": []string{"192.168.0.1"}},
			"exclude sub out": map[string]any{"subnets": []string{"10.0.0.0/24"}, "exclude_subnets": []string{"10.9.0.0/28"}},
			"tiny prefix":     map[string]any{"subnets": []string{"10.0.0.0/32"}},
			"bad exclude ip":  map[string]any{"subnets": []string{"10.0.0.0/24"}, "exclude_ips": []string{"x"}},
			"exclude ip cidr": map[string]any{"subnets": []string{"10.0.0.0/24"}, "exclude_ips": []string{"10.0.0.1/32"}},
		} {
			t.Run(name, func(t *testing.T) {
				r, b := e.do(http.MethodPut, cpath("net1", "east"), "east", body)
				assertProblem(t, r, b, 400)
			})
		}
		r, b := e.do(http.MethodPut, cpath("Bad_Net", "east"), "east", reg24)
		assertProblem(t, r, b, 400)
	})
}

func TestAllocateIdempotency(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("net1", "east", reg24)
		r1, a1, _ := e.allocate("net1", "east", map[string]any{"workload_id": "ns/pod/uid1"})
		if r1.StatusCode != 201 {
			t.Fatalf("first allocate = %d, want 201", r1.StatusCode)
		}
		if ct := r1.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("content type %q", ct)
		}
		if len(a1.IPs) != 1 || !strings.HasSuffix(a1.IPs[0], "/24") || a1.WorkloadID != "ns/pod/uid1" || a1.Network != "net1" {
			t.Fatalf("unexpected allocation %+v", a1)
		}
		if len(a1.References) != 1 || a1.References[0].Cluster != "east" || a1.References[0].AllocatedAt == "" {
			t.Fatalf("unexpected references %+v", a1.References)
		}
		r2, a2, _ := e.allocate("net1", "east", map[string]any{"workload_id": "ns/pod/uid1"})
		if r2.StatusCode != 200 {
			t.Fatalf("repeat allocate = %d, want 200", r2.StatusCode)
		}
		if a2.IPs[0] != a1.IPs[0] {
			t.Fatalf("repeat returned %v, want existing %v", a2.IPs, a1.IPs)
		}
		if a2.References[0].AllocatedAt != a1.References[0].AllocatedAt {
			t.Fatal("existing allocation must be returned unchanged")
		}
		// a different workload gets a different IP
		_, a3, _ := e.allocate("net1", "east", map[string]any{"workload_id": "ns/pod/uid2"})
		if a3.IPs[0] == a1.IPs[0] {
			t.Fatal("two workloads share an IP")
		}
	})
}

func TestTwoClustersSameSubnetGetDifferentIPs(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("shared", "east", reg24)
		e.mustRegister("shared", "west", reg24)
		r1, a1, _ := e.allocate("shared", "east", map[string]any{"workload_id": "w"})
		r2, a2, _ := e.allocate("shared", "west", map[string]any{"workload_id": "w"})
		if r1.StatusCode != 201 || r2.StatusCode != 201 {
			t.Fatalf("statuses %d %d", r1.StatusCode, r2.StatusCode)
		}
		if a1.IPs[0] == a2.IPs[0] {
			t.Fatalf("both clusters received %s", a1.IPs[0])
		}
	})
}

func TestAllocateRequestedIPConflicts(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("net1", "east", map[string]any{"subnets": []string{"10.50.0.0/24"}, "exclude_ips": []string{"10.50.0.1"}, "exclude_subnets": []string{"10.50.0.16/28"}})
		r, a, _ := e.allocate("net1", "east", map[string]any{"workload_id": "w1", "owner": "ns/claimA", "requested_ips": []string{"10.50.0.100/24"}})
		if r.StatusCode != 201 || a.IPs[0] != "10.50.0.100/24" || a.Owner != "ns/claimA" {
			t.Fatalf("static request: %d %+v", r.StatusCode, a)
		}
		cases := map[string]map[string]any{
			"held by different owner": {"workload_id": "w2", "owner": "ns/claimB", "requested_ips": []string{"10.50.0.100/24"}},
			"held, no owner":          {"workload_id": "w3", "requested_ips": []string{"10.50.0.100/24"}},
			"excluded ip":             {"workload_id": "w4", "requested_ips": []string{"10.50.0.1/24"}},
			"excluded subnet":         {"workload_id": "w5", "requested_ips": []string{"10.50.0.20/24"}},
			"outside pool":            {"workload_id": "w6", "requested_ips": []string{"10.99.0.5/24"}},
			"network address":         {"workload_id": "w7", "requested_ips": []string{"10.50.0.0/24"}},
		}
		for name, body := range cases {
			t.Run(name, func(t *testing.T) {
				r, _, b := e.allocate("net1", "east", body)
				assertProblem(t, r, b, 409)
			})
		}
		// nothing leaked: the rejected workloads hold no reference
		_, b := e.do(http.MethodGet, cpath("net1", "east")+"/allocations", "east", nil)
		var l struct{ References []wireAlloc }
		_ = json.Unmarshal(b, &l)
		if len(l.References) != 1 {
			t.Fatalf("want 1 allocation, got %d", len(l.References))
		}
	})
}

func TestAllocateValidation(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("net1", "east", reg24)
		for name, body := range map[string]any{
			"bad json":      "[",
			"no workload":   map[string]any{},
			"bad requested": map[string]any{"workload_id": "w", "requested_ips": []string{"zzz"}},
			"two v4":        map[string]any{"workload_id": "w", "requested_ips": []string{"10.50.0.5/24", "10.50.0.6/24"}},
		} {
			t.Run(name, func(t *testing.T) {
				r, _, b := e.allocate("net1", "east", body)
				assertProblem(t, r, b, 400)
			})
		}
		// unknown network / unregistered cluster -> 404
		r, _, b := e.allocate("nope", "east", map[string]any{"workload_id": "w"})
		assertProblem(t, r, b, 404)
		r, _, b = e.allocate("net1", "other", map[string]any{"workload_id": "w"})
		assertProblem(t, r, b, 404)
		// unknown fields are ignored
		r, _, _ = e.allocate("net1", "east", map[string]any{"workload_id": "w", "future_field": 1, "metadata": map[string]string{"node": "n1"}})
		if r.StatusCode != 201 {
			t.Fatalf("unknown fields must be ignored, got %d", r.StatusCode)
		}
	})
}

func TestReleaseFreesIPAndIsIdempotent(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("net1", "east", map[string]any{"subnets": []string{"10.60.0.0/30"}})
		_, a1, _ := e.allocate("net1", "east", map[string]any{"workload_id": "ns/p/1"})
		_, a2, _ := e.allocate("net1", "east", map[string]any{"workload_id": "ns/p/2"})
		if r, _, _ := e.allocate("net1", "east", map[string]any{"workload_id": "ns/p/3"}); r.StatusCode != 503 {
			t.Fatalf("expected exhaustion, got %d", r.StatusCode)
		}
		for i := 0; i < 2; i++ {
			if r := e.release("net1", "east", "ns/p/1"); r.StatusCode != 204 {
				t.Fatalf("release #%d = %d, want 204", i+1, r.StatusCode)
			}
		}
		if r := e.release("net1", "east", "never/existed/x"); r.StatusCode != 204 {
			t.Fatalf("release of unknown workload = %d, want 204", r.StatusCode)
		}
		if r := e.release("unknownnet", "east", "x"); r.StatusCode != 204 {
			t.Fatalf("release on unknown network = %d, want 204", r.StatusCode)
		}
		r, a3, _ := e.allocate("net1", "east", map[string]any{"workload_id": "ns/p/3"})
		if r.StatusCode != 201 {
			t.Fatalf("allocate after release = %d", r.StatusCode)
		}
		if a3.IPs[0] != a1.IPs[0] {
			t.Fatalf("got %s, want freed %s", a3.IPs[0], a1.IPs[0])
		}
		if a3.IPs[0] == a2.IPs[0] {
			t.Fatal("double assignment")
		}
	})
}

func TestPoolExhaustion503RetryAfter(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("tiny", "east", map[string]any{"subnets": []string{"10.70.0.0/30"}})
		for i := 0; i < 2; i++ {
			if r, _, _ := e.allocate("tiny", "east", map[string]any{"workload_id": fmt.Sprint("w", i)}); r.StatusCode != 201 {
				t.Fatalf("alloc %d = %d", i, r.StatusCode)
			}
		}
		r, _, b := e.allocate("tiny", "east", map[string]any{"workload_id": "w-extra"})
		assertProblem(t, r, b, 503)
		if ra := r.Header.Get("Retry-After"); ra == "" {
			t.Fatal("503 must carry Retry-After")
		}
	})
}

func TestReferenceCountingCoHold(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("vmnet", "A", reg24)
		e.mustRegister("vmnet", "B", reg24)
		e.mustRegister("vmnet", "C", reg24)
		_, a, _ := e.allocate("vmnet", "A", map[string]any{"workload_id": "a1", "owner": "ns/vm"})
		ip := a.IPs[0]
		// cross-cluster co-hold: B asks for the same IP with the same owner.
		r, b, _ := e.allocate("vmnet", "B", map[string]any{"workload_id": "b1", "owner": "ns/vm", "requested_ips": []string{ip}})
		if r.StatusCode != 200 || b.IPs[0] != ip {
			t.Fatalf("co-hold = %d %+v", r.StatusCode, b)
		}
		if len(b.References) != 1 || b.References[0].Cluster != "B" {
			t.Fatalf("response must only expose caller's reference: %+v", b.References)
		}
		// cap of two references -> third is 409
		r, _, body := e.allocate("vmnet", "C", map[string]any{"workload_id": "c1", "owner": "ns/vm", "requested_ips": []string{ip}})
		assertProblem(t, r, body, 409)
		// A releases: IP must stay allocated (B still holds it).
		if r := e.release("vmnet", "A", "a1"); r.StatusCode != 204 {
			t.Fatal(r.StatusCode)
		}
		r, _, body = e.allocate("vmnet", "C", map[string]any{"workload_id": "c2", "owner": "ns/other", "requested_ips": []string{ip}})
		assertProblem(t, r, body, 409)
		// B releases: now freed.
		if r := e.release("vmnet", "B", "b1"); r.StatusCode != 204 {
			t.Fatal(r.StatusCode)
		}
		r, _, _ = e.allocate("vmnet", "C", map[string]any{"workload_id": "c3", "requested_ips": []string{ip}})
		if r.StatusCode != 201 {
			t.Fatalf("freed IP should be allocatable, got %d", r.StatusCode)
		}
	})
}

func TestSameClusterOwnerReclaim(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("vmnet", "A", reg24)
		_, a, _ := e.allocate("vmnet", "A", map[string]any{"workload_id": "pod-old", "owner": "ns/claim"})
		// Ordered, not a map: each reclaim renames the holding reference, so the
		// last case decides which workload_id ends up holding the IP. Map
		// iteration order is randomised, which would make the final assertion
		// below pass or fail depending on the run.
		for _, tc := range []struct {
			name string
			body map[string]any
		}{
			{"with requested_ips", map[string]any{"workload_id": "pod-new", "owner": "ns/claim", "requested_ips": []string{a.IPs[0]}}},
			{"without", map[string]any{"workload_id": "pod-new2", "owner": "ns/claim"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, got, _ := e.allocate("vmnet", "A", tc.body)
				if r.StatusCode != 200 || got.IPs[0] != a.IPs[0] || got.WorkloadID != tc.body["workload_id"] {
					t.Fatalf("reclaim = %d %+v", r.StatusCode, got)
				}
			})
		}
		// "without" ran last, so pod-new2 now holds the IP.
		// old workload ids no longer hold the IP; releasing them is a no-op.
		if r := e.release("vmnet", "A", "pod-old"); r.StatusCode != 204 {
			t.Fatal(r.StatusCode)
		}
		if r, _, _ := e.allocate("vmnet", "A", map[string]any{"workload_id": "pod-new2"}); r.StatusCode != 200 {
			t.Fatalf("reclaimed ref must still hold the IP, got %d", r.StatusCode)
		}
	})
}

func TestListPaginationAndClusterScoping(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("net1", "A", reg24)
		e.mustRegister("net1", "B", reg24)
		wantA := map[string]bool{}
		for i := 0; i < 7; i++ {
			id := fmt.Sprintf("a/pod-%d/uid", i)
			e.allocate("net1", "A", map[string]any{"workload_id": id})
			wantA[id] = true
		}
		bIDs := map[string]bool{}
		bIPs := map[string]bool{}
		for i := 0; i < 5; i++ {
			id := fmt.Sprintf("b/pod-%d/uid", i)
			_, a, _ := e.allocate("net1", "B", map[string]any{"workload_id": id})
			bIDs[id] = true
			bIPs[bareIP(a.IPs[0])] = true
		}
		// co-hold one of B's IPs from A so that one allocation has references on both clusters.
		_, bFirst, _ := e.allocate("net1", "B", map[string]any{"workload_id": "b/shared", "owner": "ns/vm"})
		r, shared, _ := e.allocate("net1", "A", map[string]any{"workload_id": "a/shared", "owner": "ns/vm", "requested_ips": []string{bFirst.IPs[0]}})
		if r.StatusCode != 200 {
			t.Fatalf("co-hold = %d", r.StatusCode)
		}
		wantA["a/shared"] = true
		_ = shared

		var got []string
		token, pages := "", 0
		for {
			q := "?limit=3"
			if token != "" {
				q += "&continue=" + url.QueryEscape(token)
			}
			resp, body := e.do(http.MethodGet, cpath("net1", "A")+"/allocations"+q, "A", nil)
			if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("list = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
			}
			var raw map[string]json.RawMessage
			_ = json.Unmarshal(body, &raw)
			if _, ok := raw["references"]; !ok {
				t.Fatalf("missing references: %s", body)
			}
			if _, ok := raw["continue"]; !ok {
				t.Fatalf("missing continue: %s", body)
			}
			var page struct {
				References []wireAlloc `json:"references"`
				Continue   string      `json:"continue"`
			}
			if err := json.Unmarshal(body, &page); err != nil {
				t.Fatal(err)
			}
			pages++
			if len(page.References) > 3 {
				t.Fatalf("page larger than limit: %d", len(page.References))
			}
			for _, a := range page.References {
				got = append(got, a.WorkloadID)
				if bIDs[a.WorkloadID] || strings.HasPrefix(a.WorkloadID, "b/") {
					t.Fatalf("cluster A list leaked B workload %q", a.WorkloadID)
				}
				for _, ref := range a.References {
					if ref.Cluster != "A" {
						t.Fatalf("cluster A list exposes reference of cluster %q", ref.Cluster)
					}
				}
				if bIPs[bareIP(a.IPs[0])] {
					t.Fatalf("A list contains B-only IP %s", a.IPs[0])
				}
			}
			if page.Continue == "" {
				break
			}
			token = page.Continue
			if pages > 20 {
				t.Fatal("pagination does not terminate")
			}
		}
		if pages != 3 {
			t.Fatalf("want 3 pages of <=3 for 8 items, got %d", pages)
		}
		seen := map[string]bool{}
		for _, id := range got {
			if seen[id] {
				t.Fatalf("duplicate %s", id)
			}
			seen[id] = true
		}
		if len(seen) != len(wantA) {
			t.Fatalf("got %d allocations, want %d", len(seen), len(wantA))
		}
		for id := range wantA {
			if !seen[id] {
				t.Fatalf("omitted %s", id)
			}
		}
		// empty list still has the required fields
		e.mustRegister("empty", "A", reg24)
		_, body := e.do(http.MethodGet, cpath("empty", "A")+"/allocations", "A", nil)
		if !strings.Contains(string(body), `"references":[]`) || !strings.Contains(string(body), `"continue":""`) {
			t.Fatalf("empty page: %s", body)
		}
	})
}

func TestListValidation(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("net1", "A", reg24)
		for _, q := range []string{"?limit=0", "?limit=abc", "?limit=-1", "?continue=!!!", "?continue=" + url.QueryEscape("Zm9v")} {
			r, b := e.do(http.MethodGet, cpath("net1", "A")+"/allocations"+q, "A", nil)
			assertProblem(t, r, b, 400)
		}
		r, b := e.do(http.MethodGet, cpath("ghost", "A")+"/allocations", "A", nil)
		assertProblem(t, r, b, 404)
	})
}

func TestDeregister(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("net1", "A", reg24)
		e.mustRegister("net1", "B", reg24)
		e.allocate("net1", "A", map[string]any{"workload_id": "w"})
		r, b := e.do(http.MethodDelete, cpath("net1", "A"), "A", nil)
		assertProblem(t, r, b, 409)
		if r.Header.Get("Retry-After") == "" {
			t.Fatal("deregister 409 should carry Retry-After")
		}
		e.release("net1", "A", "w")
		for i := 0; i < 2; i++ {
			if r, _ := e.do(http.MethodDelete, cpath("net1", "A"), "A", nil); r.StatusCode != 204 {
				t.Fatalf("deregister #%d = %d", i, r.StatusCode)
			}
		}
		// never-registered network
		if r, _ := e.do(http.MethodDelete, cpath("zzz", "A"), "A", nil); r.StatusCode != 204 {
			t.Fatal(r.StatusCode)
		}
		// shared pool lives on for B; A is no longer registered.
		if r, _, _ := e.allocate("net1", "B", map[string]any{"workload_id": "w"}); r.StatusCode != 201 {
			t.Fatalf("B must still work, got %d", r.StatusCode)
		}
		if r, _, _ := e.allocate("net1", "A", map[string]any{"workload_id": "w"}); r.StatusCode != 404 {
			t.Fatalf("A deregistered, want 404 got %d", r.StatusCode)
		}
		// last cluster out reaps the pool, so a new spec can be registered.
		e.release("net1", "B", "w")
		e.do(http.MethodDelete, cpath("net1", "B"), "B", nil)
		e.mustRegister("net1", "A", map[string]any{"subnets": []string{"172.16.0.0/24"}})
	})
}

func TestStatus(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("net1", "A", map[string]any{"subnets": []string{"10.80.0.0/24", "fd00:80::/64"}, "exclude_ips": []string{"10.80.0.1"}})
		e.allocate("net1", "A", map[string]any{"workload_id": "w1"})
		e.allocate("net1", "A", map[string]any{"workload_id": "w2"})
		r, b := e.do(http.MethodGet, "/v1/status", "A", nil)
		if r.StatusCode != 200 {
			t.Fatalf("status = %d", r.StatusCode)
		}
		var st struct {
			Ready                bool     `json:"ready"`
			APIVersion           string   `json:"api_version"`
			SupportedAPIVersions []string `json:"supported_api_versions"`
			Pools                map[string]struct {
				Subnets []string `json:"subnets"`
				Usage   map[string]struct {
					Allocated uint64  `json:"allocated"`
					Available *uint64 `json:"available"`
				} `json:"usage"`
			} `json:"pools"`
		}
		if err := json.Unmarshal(b, &st); err != nil {
			t.Fatal(err)
		}
		if !st.Ready || st.APIVersion != "v1" || len(st.SupportedAPIVersions) != 1 || st.SupportedAPIVersions[0] != "v1" {
			t.Fatalf("status %s", b)
		}
		p := st.Pools["net1"]
		v4 := p.Usage["IPv4"]
		// /24 -> 254 usable, minus excluded .1, minus 2 allocated.
		if v4.Allocated != 2 || v4.Available == nil || *v4.Available != 251 {
			t.Fatalf("IPv4 usage %+v (%s)", v4, b)
		}
		v6 := p.Usage["IPv6"]
		if v6.Allocated != 2 || v6.Available != nil {
			t.Fatalf("IPv6 usage %+v: available must be omitted for a /64 (%s)", v6, b)
		}
		if len(p.Subnets) != 2 {
			t.Fatalf("subnets %v", p.Subnets)
		}
	})
}

func TestDualStackAllocation(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("ds", "A", map[string]any{"subnets": []string{"10.90.0.0/24", "fd00:90::/120"}})
		r, a, _ := e.allocate("ds", "A", map[string]any{"workload_id": "w"})
		if r.StatusCode != 201 || len(a.IPs) != 2 {
			t.Fatalf("%d %+v", r.StatusCode, a)
		}
		if !strings.Contains(a.IPs[0]+a.IPs[1], "fd00:90::") || !strings.Contains(a.IPs[0]+a.IPs[1], "10.90.0.") {
			t.Fatalf("expected one address per family: %v", a.IPs)
		}
		e.release("ds", "A", "w")
		if r, _, _ := e.allocate("ds", "A", map[string]any{"workload_id": "w2"}); r.StatusCode != 201 {
			t.Fatal(r.StatusCode)
		}
	})
}

func TestEveryErrorIsProblemJSON(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("net1", "A", reg24)
		tests := []struct {
			name, method, path, identity string
			body                         any
			want                         int
		}{
			{"unknown endpoint", "GET", "/nope", "A", nil, 404},
			{"unknown v2", "GET", "/v2/status", "A", nil, 404},
			{"method not allowed", "PATCH", cpath("net1", "A"), "A", nil, 405},
			{"status method", "POST", "/v1/status", "A", nil, 405},
			{"bad network name", "GET", cpath("UPPER", "A") + "/allocations", "A", nil, 400},
			{"no identity", "GET", cpath("net1", "A") + "/allocations", "", nil, 403},
			{"cluster mismatch", "GET", cpath("net1", "A") + "/allocations", "B", nil, 403},
			{"cluster mismatch release", "DELETE", cpath("net1", "A") + "/allocations/x", "B", nil, 403},
			{"status without identity", "GET", "/v1/status", "", nil, 403},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				r, b := e.do(tc.method, tc.path, tc.identity, tc.body)
				assertProblem(t, r, b, tc.want)
			})
		}
	})
}

func TestPercentEncodedWorkloadID(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		e.mustRegister("net1", "A", reg24)
		id := "tenant-a/my-pod-abc123/d4e5f6"
		e.allocate("net1", "A", map[string]any{"workload_id": id})
		if r := e.release("net1", "A", id); r.StatusCode != 204 {
			t.Fatal(r.StatusCode)
		}
		_, b := e.do(http.MethodGet, cpath("net1", "A")+"/allocations", "A", nil)
		if !strings.Contains(string(b), `"references":[]`) {
			t.Fatalf("encoded workload id was not released: %s", b)
		}
	})
}

func TestConcurrentAllocateNeverDoubleAssigns(t *testing.T) {
	eachStack(t, func(t *testing.T, e *env) {
		clusters := []string{"A", "B", "C", "D"}
		for _, c := range clusters {
			e.mustRegister("big", c, map[string]any{"subnets": []string{"10.100.0.0/24"}})
		}
		var mu sync.Mutex
		ips := map[string]string{}
		var wg sync.WaitGroup
		for i := 0; i < 80; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := clusters[i%len(clusters)]
				id := fmt.Sprintf("w-%d", i)
				r, a, _ := e.allocate("big", c, map[string]any{"workload_id": id})
				if r.StatusCode != 201 {
					t.Errorf("%s: status %d", id, r.StatusCode)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if prev, dup := ips[a.IPs[0]]; dup {
					t.Errorf("IP %s given to both %s and %s/%s", a.IPs[0], prev, c, id)
				}
				ips[a.IPs[0]] = c + "/" + id
			}()
		}
		wg.Wait()
	})
}
