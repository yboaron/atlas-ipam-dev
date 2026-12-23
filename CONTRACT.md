# Contract

This server implements the OKEP-6831 external IPAM plugin HTTP contract (v1)
as the plugin side; OVN-Kubernetes is the client.

## Pinned source

- ovn-kubernetes commit: `eff49d1be800fad372dade3d290255a4fe35a665`
- OpenAPI: https://github.com/ovn-kubernetes/ovn-kubernetes/blob/eff49d1be800fad372dade3d290255a4fe35a665/docs/okeps/okep-6831-external-ipam-plugin/openapi.yaml
- OKEP prose: https://github.com/ovn-kubernetes/ovn-kubernetes/blob/eff49d1be800fad372dade3d290255a4fe35a665/docs/okeps/okep-6831-external-ipam-plugin/okep-6831-external-ipam-plugin.md

`api/openapi.yaml` is a byte-identical copy of the pinned OpenAPI file and must
not be edited. When prose and OpenAPI disagree, the OpenAPI wins.

## Implementation choices within the contract

- **Allocator engine**: `github.com/metal-stack/go-ipam` v1.15.2 (MIT), one
  namespace per network and one prefix per subnet. The latest releases
  (v1.16+) require Go 1.27, so v1.15.2 is pinned. It sits behind
  `internal/allocator.Allocator`; a second, linear-scan `Simple` implementation
  exists to prove swappability. go-ipam has no hard exclusions, so exclusions
  are enforced in the wrapper (excluded addresses it scans over are parked).
  go-ipam reserves the network and broadcast address of IPv4 subnets (and the
  network address of IPv6 subnets); those are never handed out.
- **Store**: `internal/store.Store` with SQLite (`modernc.org/sqlite`, pure Go)
  and in-memory implementations. The store is the source of truth; allocator
  state is rebuilt from it at startup.
- **Concurrency**: all mutating operations run under one mutex in
  `internal/service`, and the store additionally enforces unique
  `(network, ip)` and `(network, cluster, workload_id)`.
- **Authentication**: `internal/auth.Authenticator` returns the caller's
  cluster identity. `MTLS` is the production implementation and takes the
  identity from the client certificate's Common Name, which the handshake has
  verified against `-tls-client-ca`; `RequireAndVerifyClientCert` is what makes
  the CN trustworthy, so the client CA is required, not optional. Dev
  implementations: `Header` (default header `X-Cluster-Identity`) and `Static`.
  A `{cluster}` path value that differs from the identity is rejected with 403.
  It fails closed: the server refuses to start with no authenticator, and a
  failed authentication yields 403 (the OpenAPI defines no 401). `-auth=none`
  must be requested explicitly. `GET /v1/status` requires an identity but not a
  matching cluster. Server and client certificates are both re-read on change,
  so rotation needs no restart on either side.

## Behaviour notes

- Subnets: one per address family (max two); IPv4 prefix length 1-30, IPv6 1-126.
  `exclude_ips` are bare IPs and `exclude_subnets` CIDRs, all inside `subnets`.
  Register comparison is on the normalised, sorted sets.
- Allocate: idempotent on `(network, cluster, workload_id)` (200, unchanged);
  otherwise 201. `requested_ips` are CIDRs with at most one per family. A
  requested IP that is excluded, outside the subnets, held by a different owner
  (or by any holder when no `owner` is sent) or would exceed two references
  yields 409. Same-cluster owner reclaim and cross-cluster co-hold follow the
  OpenAPI description; reclaim without `requested_ips` picks the owner's
  allocation already referenced by the calling cluster. Pool exhaustion is 503
  with `Retry-After`. `metadata` is accepted and ignored.
- Responses to allocate and list contain only the calling cluster's reference,
  never another cluster's.
- Release is idempotent (204 even for unknown networks/workloads); the IP is
  freed when its last reference is removed.
- Deregister returns 409 with `Retry-After` while the cluster holds
  allocations; the shared pool is reaped when the last cluster deregisters.
- List: keyset pagination on the calling cluster's `workload_id`; the opaque
  `continue` token encodes the last workload id returned. Default page size 100,
  maximum 1000.
- Status `usage.available` is omitted for families too large to count (/64).
- Unknown request fields are ignored. Unknown paths/methods return problem+json
  404/405.
