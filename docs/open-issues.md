# Open issues

Known gaps in this server, with enough context to pick one up.

**Scope.** Everything here can be resolved by changing this repository
alone. Questions that also need OVN-K or Plexus to move belong in the
PoC's [external IPAM open
questions](https://github.com/yboaron/plexus/blob/poc/external-ipam/docs/external-ipam-poc-open-questions.md);
comments on the OKEP itself go to [ovn-kubernetes PR
#6832](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/6832). The
test: *can this be fixed without touching another repo?*

Settled behaviour is not listed here — see [README](../README.md) for the
HA model, the health ports, and the deployment shape.

---

## 1. Any certificate from the client CA can claim any cluster

**What happens today.** With `-auth=mtls` the identity is the client
certificate's Common Name, verified against `-tls-client-ca` during the
handshake (`internal/auth/auth.go`). There is no list of which cluster
names may exist, so **any** certificate the CA signed is accepted, with
whatever CN it carries.

**Why that matters.** The CA is the only boundary. If the same CA signs
anything else in the environment — a monitoring client, a second service,
a developer's cert — the holder can set `CN=plexus-hub` and operate on
that cluster's allocations. Nothing in the server notices, because the
handshake succeeded and the CN matched the path.

**Direction.** An `-auth-mtls-allowed-clusters` list, checked after
authentication: a CN outside it is rejected even with a valid
certificate. Cheap, and it turns "trust the CA completely" into "trust
the CA for these names". A dedicated client CA used for nothing else is
the deployment-side half of the same problem.

**See also:** OKEP review comment 7 — who may issue client certificates
is unspecified, and the obvious answer (reuse the cluster CA) is
insecure.

---

## 2. The schema has no version, so it cannot be changed

**What happens today.** `openSQL` applies `schemaStatements()` with
`CREATE TABLE IF NOT EXISTS` under a lock (`internal/store/sql.go`).
That makes concurrent *creation* safe, which is what the lock was added
for, but there is no schema version recorded anywhere and no migration
path.

**Why that matters.** The first change to a table shape has no safe
rollout. `IF NOT EXISTS` skips an existing table rather than altering
it, so an upgraded binary runs against the old schema and fails
somewhere further in — and with two replicas, an upgrade is a rolling
one, so old and new run against the same database at the same time.

**Direction.** A `schema_version` row written under the same lock the
creation already takes, and an ordered migration list. Worth doing
before the schema needs to change rather than after.

---

## 3. No metrics

**What happens today.** No Prometheus endpoint, no `expvar`, nothing but
logs and `/v1/status`.

**Why that matters.** The server is on the critical path for every pod
start on an external-IPAM network. Pool exhaustion, a rising allocation
error rate, or lease churn between replicas are all invisible until pods
stop starting — and then they surface as `ContainerCreating`, which says
nothing about the cause.

**Direction.** Allocation/release counts and failures by network and
cluster, pool utilisation per family, request latency, and whether this
replica holds the lease. Pool utilisation is the one with a clear
alerting threshold.

**See also:** PoC open question 11 covers the end-to-end version of this,
including surfacing IPAM health on the CUDN; this entry is only the
server's half.

---

## 4. A decommissioned cluster's allocations cannot be reclaimed

**What happens today.** `Deregister` refuses with `ErrNotEmpty` while
the cluster still holds allocations (`internal/service/service.go`), and
there is no force path. Restart reconcile releases orphans only for a
cluster whose cluster-manager comes back.

**Why that matters.** A cluster that is deleted, or permanently
unreachable, holds its addresses forever. On a stretched subnet those
addresses cannot be reused by anyone else, so the pool leaks with no way
to recover it short of editing the database.

**Direction.** An explicit admin force-release — deterministic and
auditable — before any background sweeper. A sweeper needs a notion of
"gone for long enough", which is a policy the server has no way to judge
on its own.

**See also:** PoC open question 9; the OKEP leaves this TBD.
