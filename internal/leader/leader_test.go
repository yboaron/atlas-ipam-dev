package leader

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

// openDB connects to the test database and clears any lease left by an
// earlier run, which would otherwise make a test wait out a TTL it did not
// set.
func openDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("ATLAS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ATLAS_TEST_POSTGRES_DSN not set")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("ping postgres: %v", err)
	}
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM leader_lease`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newElector(t *testing.T, db *sql.DB, identity string, ttl time.Duration) *Elector {
	t.Helper()
	e, err := New(t.Context(), Config{
		DB: db, Identity: identity, LeaseID: "test", TTL: ttl, RenewInterval: ttl / 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// TestOnlyOneCandidateLeads is the guarantee the whole feature rests on: the
// allocator keeps free-address state in memory, so a second writer would
// hand out addresses the first already gave away.
func TestOnlyOneCandidateLeads(t *testing.T) {
	db := openDB(t)
	a := newElector(t, db, "replica-a", 10*time.Second)
	b := newElector(t, db, "replica-b", 10*time.Second)

	gotA, err := a.tryAcquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	gotB, err := b.tryAcquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !gotA {
		t.Fatal("the first candidate should have taken a free lease")
	}
	if gotB {
		t.Fatal("a second candidate took a lease that was already held")
	}
}

func TestLeaderRenewsWithoutLosingTheLease(t *testing.T) {
	db := openDB(t)
	a := newElector(t, db, "replica-a", 10*time.Second)

	for i := 0; i < 3; i++ {
		held, err := a.tryAcquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if !held {
			t.Fatalf("the holder lost its own lease on renewal %d", i)
		}
	}
}

// TestStandbyTakesOverAfterExpiry covers the ungraceful case: a leader that
// crashes cannot release, so the only thing that frees the lease is time.
func TestStandbyTakesOverAfterExpiry(t *testing.T) {
	db := openDB(t)
	ttl := 2 * time.Second
	a := newElector(t, db, "replica-a", ttl)
	b := newElector(t, db, "replica-b", ttl)

	if held, err := a.tryAcquire(t.Context()); err != nil || !held {
		t.Fatalf("replica-a should lead: %v %v", held, err)
	}
	// replica-a "crashes" here: it simply stops renewing.
	if held, err := b.tryAcquire(t.Context()); err != nil || held {
		t.Fatalf("replica-b must not take an unexpired lease: %v %v", held, err)
	}

	deadline := time.Now().Add(ttl + 3*time.Second)
	for {
		held, err := b.tryAcquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if held {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("replica-b did not take over within the %s TTL", ttl)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestGracefulReleaseIsImmediate covers the ordinary rollout: a leader that
// shuts down cleanly should not cost a TTL of downtime.
func TestGracefulReleaseIsImmediate(t *testing.T) {
	db := openDB(t)
	ttl := 30 * time.Second
	a := newElector(t, db, "replica-a", ttl)
	b := newElector(t, db, "replica-b", ttl)

	if held, _ := a.tryAcquire(t.Context()); !held {
		t.Fatal("replica-a should lead")
	}
	a.release(t.Context())

	held, err := b.tryAcquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !held {
		t.Fatal("a released lease should be available at once, not after the TTL")
	}
}

// TestReleaseOnlyAffectsOwnLease guards against a departing replica
// releasing the lease its successor already holds.
func TestReleaseOnlyAffectsOwnLease(t *testing.T) {
	db := openDB(t)
	ttl := 30 * time.Second
	a := newElector(t, db, "replica-a", ttl)
	b := newElector(t, db, "replica-b", ttl)

	if held, _ := a.tryAcquire(t.Context()); !held {
		t.Fatal("replica-a should lead")
	}
	a.release(t.Context())
	if held, _ := b.tryAcquire(t.Context()); !held {
		t.Fatal("replica-b should have taken over")
	}

	// A late release from the old leader must be a no-op.
	a.release(t.Context())

	if held, err := b.tryAcquire(t.Context()); err != nil || !held {
		t.Fatalf("replica-b lost its lease to a stale release: %v %v", held, err)
	}
}

// TestRunInvokesCallbacksAndReleasesOnShutdown exercises the loop rather
// than the SQL: leadership should start once and release on cancellation so
// the standby is not left waiting out a TTL.
func TestRunInvokesCallbacksAndReleasesOnShutdown(t *testing.T) {
	db := openDB(t)
	a := newElector(t, db, "replica-a", 3*time.Second)

	ctx, cancel := context.WithCancel(t.Context())
	var mu sync.Mutex
	started, stopped := 0, 0
	done := make(chan error, 1)

	go func() {
		done <- a.Run(ctx,
			func(context.Context) error { mu.Lock(); started++; mu.Unlock(); return nil },
			func() { mu.Lock(); stopped++; mu.Unlock() })
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		s := started
		mu.Unlock()
		if s == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never became leader")
		}
		time.Sleep(50 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}

	mu.Lock()
	gotStarted, gotStopped := started, stopped
	mu.Unlock()
	if gotStarted != 1 || gotStopped != 1 {
		t.Fatalf("started=%d stopped=%d, want 1 and 1", gotStarted, gotStopped)
	}

	// Shutdown should have freed the lease for the next replica.
	b := newElector(t, db, "replica-b", 3*time.Second)
	if held, err := b.tryAcquire(t.Context()); err != nil || !held {
		t.Fatalf("lease was not released on shutdown: %v %v", held, err)
	}
}

func TestNewValidatesConfig(t *testing.T) {
	db := openDB(t)
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"no DB", Config{Identity: "a"}},
		{"no identity", Config{DB: db}},
		{"renew interval at or above TTL", Config{DB: db, Identity: "a", TTL: time.Second, RenewInterval: time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if e, err := New(t.Context(), tc.cfg); err == nil || e != nil {
				t.Fatalf("want an error, got %v %v", e, err)
			}
		})
	}
}
