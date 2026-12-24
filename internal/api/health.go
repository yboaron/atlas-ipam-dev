package api

import (
	"net/http"
)

// NewHealthHandler builds the liveness and readiness endpoints, which are
// served on their own port, unauthenticated.
//
// They are separate from the main API for a reason that only shows up on a
// cluster: when the API requires a client certificate, kubelet cannot probe
// it. kubelet has no certificate to offer, so the handshake fails and the
// probe fails -- for the leader exactly as much as for a standby. Pointing a
// readinessProbe at an mTLS endpoint therefore leaves every replica NotReady
// forever and the Service with no endpoints at all, which is a far worse
// failure than the one the probe was meant to catch.
//
// What leaks here is whether this replica is the leader. That is not
// sensitive -- it is observable anyway from which replica answers -- and it
// buys an ordinary HTTP probe.
//
//   - /livez  is about the process: it answers while the server is running,
//     and says nothing about leadership. A standby is alive and must not be
//     restarted for failing to be the leader; that would destroy the warm
//     spare that makes failover fast.
//   - /readyz is about whether this replica can serve, which for a
//     single-writer service means: is it the leader.
//
// A caveat about /readyz, because it is tempting and wrong under a
// Deployment: do not point a Kubernetes readinessProbe at it. Exactly one
// replica would ever be Ready, so availableReplicas sticks below the desired
// count and `kubectl rollout status` never completes; worse, a rolling
// update deadlocks, because the old leader cannot be terminated until the
// new pod is Ready and the new pod cannot lead until the old one releases
// the lease. On Kubernetes, probe /livez and let leader routing fall to the
// retriable 503 the standby already returns. /readyz is for infrastructure
// that health-checks without those constraints -- an external load balancer.
func NewHealthHandler(ready func() bool) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, r *http.Request) {
		writePlain(w, http.StatusOK, "ok")
	})

	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if ready == nil || ready() {
			writePlain(w, http.StatusOK, "ok")
			return
		}
		// 503 is what takes this replica out of a Service's endpoints.
		writePlain(w, http.StatusServiceUnavailable, "not the leader")
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writePlain(w, http.StatusNotFound, "not found")
	})
	return mux
}

func writePlain(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body + "\n"))
}
