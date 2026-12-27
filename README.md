# atlas-ipam-dev

A small HTTP/JSON IPAM server implementing the **plugin side** of OKEP-6831
(OVN-Kubernetes external IPAM) for primary Layer2 CUDNs. The wire contract is
frozen in [`api/openapi.yaml`](api/openapi.yaml); see [CONTRACT.md](CONTRACT.md)
for the pinned upstream commit and implementation choices, and
[docs/open-issues.md](docs/open-issues.md) for known gaps in this server.

Layout:

| Path | Purpose |
|------|---------|
| `cmd/ipam-server` | main, flag wiring |
| `internal/api` | HTTP handlers, routing, problem+json |
| `internal/service` | business rules tying allocator and store together |
| `internal/allocator` | `Allocator` interface; go-ipam and simple implementations |
| `internal/store` | `Store` interface; SQLite, PostgreSQL and in-memory implementations |
| `internal/leader` | single-writer election on a lease row in the shared database |
| `internal/auth` | `Authenticator` interface; mTLS (production) plus header and static dev implementations |

## Build, test, run

```sh
make build          # CGO-free binary in bin/ipam-server
make test           # go test -race ./...
make test-postgres  # the same, plus the PostgreSQL and leader-election suites
bin/ipam-server -listen :9500 -db /tmp/ipam.db
```

`make test` **skips** the PostgreSQL store and the leader election, because
they need a server and `ATLAS_TEST_POSTGRES_DSN` is unset — which is the
whole HA story. `make test-postgres` starts a throwaway PostgreSQL in Docker
and runs everything.

Flags: `-store sqlite|postgres|memory`, `-db PATH`, `-dsn URL`,
`-allocator goipam|simple`, `-auth mtls|header|static|none`,
`-auth-header NAME`, `-auth-static-cluster ID`, `-tls-cert PATH`,
`-tls-key PATH`, `-tls-client-ca PATH`, `-retry-after 5s`,
`-health-listen ADDR`, `-leader-election`, `-identity NAME`,
`-lease-ttl 15s`.

Whatever the mode, the `{cluster}` in the path must equal the authenticated
identity or the request gets 403, and the server refuses to start with an
unknown or empty auth mode.

`-auth mtls` is the production mode: the identity is the client certificate's
Common Name, and the server serves HTTPS with
`RequireAndVerifyClientCert` against `-tls-client-ca`. That CA is what makes
the identity trustworthy — without it any caller could present a self-signed
certificate naming any cluster — so it is required rather than optional. The
server certificate is re-read when the files change, so an issuer can rotate
it without a restart.

```sh
bin/ipam-server -listen :9500 -auth mtls \
  -tls-cert /etc/atlas/tls/tls.crt \
  -tls-key /etc/atlas/tls/tls.key \
  -tls-client-ca /etc/atlas/tls/client-ca.crt
```

The default `header` authenticator trusts `X-Cluster-Identity` and is
development only: anyone who can reach the server can claim any identity.

## High availability

This server is **not stateless**, and that shapes everything below. The
allocator holds the free-address set in memory, rebuilt by replaying the
store at startup, and allocates under a process-local lock. Two replicas
serving at once would each hand out the next free address from their own
copy of that set: the unique `(network, ip)` constraint would reject the
second write, but the loser's in-memory state is then wrong and stays
wrong. **Leader election is therefore a correctness requirement, not an
availability feature.**

```sh
bin/ipam-server -listen :9500 -health-listen :9501 \
  -store postgres -dsn "$ATLAS_DSN" \
  -leader-election -identity "$POD_NAME" -lease-ttl 15s
```

- `-store postgres` is required: the lease and the allocations must live in
  the same database, or two replicas could each lead their own reality.
- `-dsn` defaults to `$ATLAS_DSN`. A DSN carries a password, and an
  argument is visible in the pod spec and in `ps`.
- `-identity` defaults to `$POD_NAME`. It must be unique per process and
  stable for its lifetime; two replicas sharing one would each mistake the
  other's lease for their own.
- The lease is a database row rather than a Kubernetes `Lease`: the
  database is already a hard dependency so this adds none and avoids
  client-go, and it keeps the server deployable outside Kubernetes.

A replica that cannot renew **steps down** rather than retrying — serving
writes while unable to prove it holds the lease is the one thing that
breaks the guarantee. A replica that becomes leader builds a **fresh**
allocator, because replaying the store onto one that already holds those
addresses fails, and this is the path a replica that led before takes.

A standby answers **503 with `Retry-After`** to every API route, which the
OKEP contract already requires clients to retry, so a failover looks to the
caller like one slow request.

### Health endpoints

`-health-listen` serves `/livez` and `/readyz` unauthenticated on a
separate plaintext port. They are separate for a reason that only shows up
on a cluster: under `-auth mtls` the API port demands a client certificate
that kubelet does not have, so a probe against it fails the handshake for
the leader exactly as for a standby — leaving every replica NotReady and
the Service with no endpoints at all.

- `/livez` — the process is up. Says nothing about leadership: a standby is
  healthy, and restarting it for not leading would destroy the warm spare
  that makes failover fast.
- `/readyz` — this replica is the leader.

**Do not point a Kubernetes `readinessProbe` at `/readyz`.** Only one
replica would ever be Ready, so `availableReplicas` sticks below the
desired count and `kubectl rollout status` never completes; worse, a
rolling update deadlocks, because the old leader cannot be terminated until
the new pod is Ready and the new pod cannot lead until the old one
releases. Probe `/livez` and let the standby's retriable 503 handle leader
routing. `/readyz` is for infrastructure that health-checks without those
constraints — an external load balancer, which is how the kind environment
routes only to the leader.

### Deploying

```sh
kubectl apply -k deploy/ha     # PostgreSQL + 2 replicas + Service
deploy/ha/verify.sh            # prove the rollout, election and failover
```

`deploy/ha/verify.sh` checks the things that only a real cluster shows: the
rollout completes, exactly one replica leads, a retrying client reaches the
leader through the Service, and deleting the leader moves leadership.

## curl examples

```sh
H='X-Cluster-Identity: east'
B=http://localhost:9500/v1

# register (204; repeat is 204, a different spec is 409)
curl -i -X PUT $B/networks/blue/clusters/east -H "$H" -H 'Content-Type: application/json' \
  -d '{"subnets":["10.50.0.0/24"],"exclude_ips":["10.50.0.1"],"exclude_subnets":["10.50.0.240/28"]}'

# allocate (201 first time, 200 on repeat with the same IP)
curl -i -X POST $B/networks/blue/clusters/east/allocations -H "$H" -H 'Content-Type: application/json' \
  -d '{"workload_id":"tenant-a/my-pod/d4e5f6"}'

# static IP with an owner
curl -i -X POST $B/networks/blue/clusters/east/allocations -H "$H" -H 'Content-Type: application/json' \
  -d '{"workload_id":"tenant-a/vm-pod/aa11","owner":"tenant-a/my-vm-claim","requested_ips":["10.50.0.100/24"]}'

# list, paginated; follow "continue" until it is empty
curl -s "$B/networks/blue/clusters/east/allocations?limit=1" -H "$H"
curl -s "$B/networks/blue/clusters/east/allocations?limit=1&continue=<token>" -H "$H"

# release (204, idempotent); the workload id is percent-encoded
curl -i -X DELETE "$B/networks/blue/clusters/east/allocations/tenant-a%2Fmy-pod%2Fd4e5f6" -H "$H"

# status (ready, per-family allocated/available)
curl -s $B/status -H "$H"

# deregister (409 + Retry-After while allocations remain)
curl -i -X DELETE $B/networks/blue/clusters/east -H "$H"
```

Errors are `application/problem+json`; pool exhaustion is `503` with `Retry-After`.

## kind

```sh
make kind-deploy      # builds atlas-ipam:dev, loads it into kind, applies deploy/kind
kubectl -n atlas-ipam port-forward svc/atlas-ipam 9500:9500
```

The manifests use a single replica with SQLite on an `emptyDir` (PoC only).

## License

Apache-2.0, see [LICENSE](LICENSE).
