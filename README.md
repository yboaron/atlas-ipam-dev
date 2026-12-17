# atlas-ipam-dev

A small HTTP/JSON IPAM server implementing the **plugin side** of OKEP-6831
(OVN-Kubernetes external IPAM) for primary Layer2 CUDNs. The wire contract is
frozen in [`api/openapi.yaml`](api/openapi.yaml); see [CONTRACT.md](CONTRACT.md)
for the pinned upstream commit and implementation choices.

Layout:

| Path | Purpose |
|------|---------|
| `cmd/ipam-server` | main, flag wiring |
| `internal/api` | HTTP handlers, routing, problem+json |
| `internal/service` | business rules tying allocator and store together |
| `internal/allocator` | `Allocator` interface; go-ipam and simple implementations |
| `internal/store` | `Store` interface; SQLite and in-memory implementations |
| `internal/auth` | `Authenticator` interface; header and static dev implementations |

## Build, test, run

```sh
make build        # CGO-free binary in bin/ipam-server
make test         # go test -race ./...
bin/ipam-server -listen :9500 -db /tmp/ipam.db
```

Flags: `-store sqlite|memory`, `-db PATH`, `-allocator goipam|simple`,
`-auth header|static|none`, `-auth-header NAME`, `-auth-static-cluster ID`,
`-retry-after 5s`. There is no mTLS in v1. The default `header` authenticator
trusts `X-Cluster-Identity` (development only) and the `{cluster}` in the path
must equal it, otherwise the request gets 403. The server refuses to start with
an unknown or empty auth mode.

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
