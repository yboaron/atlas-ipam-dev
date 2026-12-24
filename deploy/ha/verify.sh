#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Verify the HA manifests on a real cluster.
#
# The in-cluster behaviour differs from the local container stack in ways
# that only a cluster shows, so this is worth running before trusting the
# manifests on OCP:
#
#   1. The rollout completes. Readiness is process health, not leadership;
#      if it gated on leadership, only one replica would ever be Ready,
#      availableReplicas would stick at 1 of 2, and a rolling update would
#      deadlock -- the old leader cannot be terminated until the new pod is
#      Ready, and the new pod cannot lead until the old one releases.
#   2. Exactly one replica reports itself leader on /readyz. This is the
#      single-writer guarantee the allocator depends on.
#   3. A client that retries a 503, as the OKEP contract requires, reaches
#      the leader through the Service. Both replicas are endpoints, so some
#      requests land on the standby by design.
#   4. Deleting the leader moves leadership to the survivor.
#   5. The Service still serves afterwards.
#
# Usage:
#   deploy/ha/verify.sh [--namespace NS] [--image IMAGE] [--kind-cluster NAME]
#
# Assumes the image is already available to the cluster unless --kind-cluster
# is given, in which case it is loaded with `kind load`.

set -uo pipefail

NS=atlas-ipam
IMAGE=atlas-ipam:dev
KIND_CLUSTER=""
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

usage() { sed -n '3,27p' "$0"; }

while [[ $# -gt 0 ]]; do
  case "$1" in
    --namespace)    NS="$2"; shift 2 ;;
    --image)        IMAGE="$2"; shift 2 ;;
    --kind-cluster) KIND_CLUSTER="$2"; shift 2 ;;
    -h|--help)      usage; exit 0 ;;
    *) echo "unknown option: $1" >&2; usage >&2; exit 1 ;;
  esac
done

fails=0
ok()  { echo "  PASS: $*"; }
bad() { echo "  FAIL: $*" >&2; fails=$((fails+1)); }

CURL_IMAGE="${CURL_IMAGE:-docker.io/curlimages/curl:8.11.1}"

# probe PODIP PATH -> status from the plaintext health port.
probe() {
  kubectl -n "$NS" run "rz-$RANDOM" --rm -i --restart=Never --quiet \
    --image="$CURL_IMAGE" -- \
    -s -o /dev/null -w '%{http_code}' --max-time 5 "http://$1:9501$2" 2>/dev/null
}

# through_service -> status from /v1/status over mTLS via the Service.
through_service() {
  kubectl -n "$NS" run "svc-$RANDOM" --rm -i --restart=Never --quiet \
    --image="$CURL_IMAGE" \
    --overrides="$(cat <<JSON
{"spec":{"containers":[{"name":"c","image":"${CURL_IMAGE}",
"args":["-s","-o","/dev/null","-w","%{http_code}","--max-time","10",
"--cacert","/t/ca.crt","--cert","/t/tls.crt","--key","/t/tls.key",
"https://atlas-ipam.${NS}.svc:9500/v1/status"],
"volumeMounts":[{"name":"t","mountPath":"/t"}]}],
"volumes":[{"name":"t","secret":{"secretName":"atlas-client-cert"}}]}}
JSON
)" 2>/dev/null
}

# leader_pod prints the pod whose /readyz is 200, and the count of such pods.
leaders_now() {
  local pod ip st
  leader_pod=""
  leader_count=0
  for pod in $(kubectl -n "$NS" get pods -l app=atlas-ipam \
      --field-selector=status.phase=Running -o jsonpath='{.items[*].metadata.name}'); do
    ip=$(kubectl -n "$NS" get pod "$pod" -o jsonpath='{.status.podIP}' 2>/dev/null)
    [ -z "$ip" ] && continue
    st=$(probe "$ip" /readyz)
    echo "  ${pod} /readyz -> ${st}" >&2
    if [ "$st" = "200" ]; then leader_pod="$pod"; leader_count=$((leader_count+1)); fi
  done
}

echo "=== preparing PKI for the in-cluster service ==="
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
svc="atlas-ipam.${NS}.svc"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 \
  -keyout "$d/ca.key" -out "$d/ca.crt" -subj "/CN=atlas-verify-ca" 2>/dev/null
openssl req -newkey rsa:2048 -nodes -keyout "$d/tls.key" -out "$d/s.csr" \
  -subj "/CN=${svc}" 2>/dev/null
openssl x509 -req -in "$d/s.csr" -CA "$d/ca.crt" -CAkey "$d/ca.key" -CAcreateserial \
  -out "$d/tls.crt" -days 1 \
  -extfile <(printf 'subjectAltName=DNS:%s,DNS:atlas-ipam\nextendedKeyUsage=serverAuth\n' "$svc") 2>/dev/null
openssl req -newkey rsa:2048 -nodes -keyout "$d/client.key" -out "$d/c.csr" \
  -subj "/CN=verify-client" 2>/dev/null
openssl x509 -req -in "$d/c.csr" -CA "$d/ca.crt" -CAkey "$d/ca.key" -CAcreateserial \
  -out "$d/client.crt" -days 1 \
  -extfile <(printf 'extendedKeyUsage=clientAuth\n') 2>/dev/null

if [ -n "$KIND_CLUSTER" ]; then
  echo "=== loading ${IMAGE} into kind/${KIND_CLUSTER} ==="
  kind load docker-image "$IMAGE" --name "$KIND_CLUSTER" 2>&1 | tail -1
fi

echo "=== applying ==="
kubectl create namespace "$NS" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n "$NS" create secret tls atlas-ipam-serving-cert \
  --cert="$d/tls.crt" --key="$d/tls.key" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n "$NS" create configmap atlas-ipam-client-ca \
  --from-file=ca.crt="$d/ca.crt" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n "$NS" create secret generic atlas-client-cert \
  --from-file=tls.crt="$d/client.crt" --from-file=tls.key="$d/client.key" \
  --from-file=ca.crt="$d/ca.crt" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl apply -k "$HERE" >/dev/null
# The serving certificate changes every run, so restart to pick it up.
kubectl -n "$NS" rollout restart deployment/atlas-ipam >/dev/null

kubectl -n "$NS" rollout status statefulset/atlas-ipam-db --timeout=180s

echo ""
echo "--- 1. the rollout completes ---"
if kubectl -n "$NS" rollout status deployment/atlas-ipam --timeout=180s; then
  ok "the Deployment reached full availability (readiness is not leader-gated)"
else
  bad "the rollout did not complete -- is readiness gated on leadership?"
  kubectl -n "$NS" get pods -l app=atlas-ipam
fi

echo ""
echo "--- 2. exactly one replica is the leader ---"
# Wait for leadership to settle rather than sampling once: just after a
# rollout the previous holder's lease may still be running out, so a
# leaderless moment here is expected and is not the thing under test.
for _ in $(seq 1 30); do
  leaders_now
  [ "$leader_count" = "1" ] && break
  sleep 2
done
if [ "$leader_count" = "1" ]; then
  ok "exactly one leader (${leader_pod}) -- the single-writer guarantee holds"
else
  bad "expected exactly 1 leader, got ${leader_count}"
fi

echo ""
echo "--- 3. a retrying client reaches the leader through the Service ---"
# Both replicas are endpoints, so a request may land on the standby and get
# a 503 + Retry-After. The contract requires clients to retry that, so the
# test retries too: what must hold is that retrying succeeds.
got=""
for i in $(seq 1 8); do
  got=$(through_service)
  echo "  attempt ${i}: ${got}"
  [ "$got" = "200" ] && break
  sleep 2
done
if [ "$got" = "200" ]; then
  ok "a client that retries the standby's 503 reaches the leader"
else
  bad "never reached the leader through the Service (last ${got})"
fi

echo ""
echo "--- 4. deleting the leader moves leadership ---"
if [ -z "$leader_pod" ]; then
  bad "no leader to delete"
else
  old_leader="$leader_pod"
  kubectl -n "$NS" delete pod "$old_leader" --wait=false >/dev/null
  echo "  deleted ${old_leader}"
  moved=false
  for _ in $(seq 1 45); do
    leaders_now
    if [ "$leader_count" = "1" ] && [ "$leader_pod" != "$old_leader" ]; then
      moved=true
      break
    fi
    sleep 2
  done
  if [ "$moved" = true ]; then
    ok "leadership moved to ${leader_pod}"
  else
    bad "leadership did not move (count=${leader_count}, leader=${leader_pod:-none})"
  fi
fi

echo ""
echo "--- 5. the Service still serves after the failover ---"
got=""
for i in $(seq 1 10); do
  got=$(through_service)
  [ "$got" = "200" ] && break
  sleep 2
done
if [ "$got" = "200" ]; then
  ok "the Service address answers 200 after the failover"
else
  bad "the Service did not recover (last ${got})"
fi

echo ""
kubectl -n "$NS" get pods -l app=atlas-ipam \
  -o custom-columns=NAME:.metadata.name,READY:.status.containerStatuses[0].ready
echo ""
if [ "$fails" -eq 0 ]; then
  echo "In-cluster HA verification passed."
else
  echo "In-cluster HA verification failed (${fails} check(s))." >&2
fi
exit "$fails"
