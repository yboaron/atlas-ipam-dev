// Package leader elects a single active atlas replica using a lease row in
// the shared database.
//
// Election is not an optimisation here, it is what makes the rest of the
// service correct. The allocator keeps its free-address state in memory,
// rebuilt from the store at startup; two replicas serving writes would each
// hand out the same "next free" address from their own copy. The unique
// (network, ip) constraint would reject the second write, but the loser's
// in-memory state is then wrong. So exactly one replica may mutate.
//
// The lease lives in the database rather than in a Kubernetes Lease object
// for two reasons: atlas already requires the database, so this adds no new
// dependency and no client-go; and it leaves atlas deployable outside
// Kubernetes, which the OKEP treats as an external service.
package leader

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/yboaron/atlas-ipam-dev/internal/store"
)

const schema = `
CREATE TABLE IF NOT EXISTS leader_lease (
	id         TEXT PRIMARY KEY,
	holder     TEXT NOT NULL,
	expires_at TIMESTAMPTZ NOT NULL
)`

// Config describes one elector.
type Config struct {
	// DB is the shared database. All candidates must point at the same one.
	DB *sql.DB
	// Identity names this replica. Two replicas sharing an identity would
	// each believe the other's lease was their own, so it must be unique
	// per process (the pod name is the natural choice).
	Identity string
	// LeaseID names the lease, allowing several independent elections in
	// one database. Defaults to "atlas".
	LeaseID string
	// TTL is how long a lease survives without renewal; it bounds how long
	// the service is leaderless after an ungraceful leader loss. Defaults
	// to 15s.
	TTL time.Duration
	// RenewInterval is how often the leader renews. Must be comfortably
	// below TTL so a transient database blip does not cost leadership.
	// Defaults to TTL/3.
	RenewInterval time.Duration
	// Logger is optional.
	Logger *slog.Logger
}

// Elector acquires and holds the lease.
type Elector struct {
	cfg Config
}

// New validates cfg and prepares the lease table.
func New(ctx context.Context, cfg Config) (*Elector, error) {
	if cfg.DB == nil {
		return nil, errors.New("leader: DB is required")
	}
	if cfg.Identity == "" {
		return nil, errors.New("leader: identity is required")
	}
	if cfg.LeaseID == "" {
		cfg.LeaseID = "atlas"
	}
	if cfg.TTL <= 0 {
		cfg.TTL = 15 * time.Second
	}
	if cfg.RenewInterval <= 0 {
		cfg.RenewInterval = cfg.TTL / 3
	}
	if cfg.RenewInterval >= cfg.TTL {
		return nil, fmt.Errorf("leader: renew interval %s must be below TTL %s", cfg.RenewInterval, cfg.TTL)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(discard{}, nil))
	}
	// Under the shared schema lock: every candidate runs this at startup,
	// and concurrent CREATE TABLE IF NOT EXISTS races in the catalogue.
	err := store.WithPostgresSchemaLock(ctx, cfg.DB, func(ctx context.Context) error {
		_, err := cfg.DB.ExecContext(ctx, schema)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("leader: init lease table: %w", err)
	}
	return &Elector{cfg: cfg}, nil
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// tryAcquire attempts to take or renew the lease, reporting whether this
// replica holds it afterwards.
//
// The whole decision is one statement so that it is atomic without an
// explicit transaction: the WHERE clause is what makes it safe, admitting
// either the current holder renewing or anyone at all once the lease has
// expired.
func (e *Elector) tryAcquire(ctx context.Context) (bool, error) {
	const q = `
INSERT INTO leader_lease (id, holder, expires_at)
VALUES ($1, $2, now() + $3::interval)
ON CONFLICT (id) DO UPDATE
   SET holder     = EXCLUDED.holder,
       expires_at = EXCLUDED.expires_at
 WHERE leader_lease.holder = EXCLUDED.holder
    OR leader_lease.expires_at < now()
RETURNING holder`
	var holder string
	err := e.cfg.DB.QueryRowContext(ctx, q, e.cfg.LeaseID, e.cfg.Identity,
		fmt.Sprintf("%d milliseconds", e.cfg.TTL.Milliseconds())).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		// The ON CONFLICT WHERE clause rejected the update: someone else
		// holds an unexpired lease. Not an error, just not us.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("leader: acquire lease: %w", err)
	}
	return holder == e.cfg.Identity, nil
}

// release gives the lease up so a standby can take over immediately instead
// of waiting out the TTL. Best effort: a crash skips it and the TTL covers
// that case.
func (e *Elector) release(ctx context.Context) {
	_, err := e.cfg.DB.ExecContext(ctx,
		`DELETE FROM leader_lease WHERE id = $1 AND holder = $2`, e.cfg.LeaseID, e.cfg.Identity)
	if err != nil {
		e.cfg.Logger.Warn("could not release leader lease", "err", err)
	}
}

// Run blocks until ctx is cancelled, calling onStarted once when leadership
// is acquired and onStopped if it is subsequently lost.
//
// Leadership is lost rather than retried on a renewal failure. Continuing to
// serve writes while unable to prove the lease is held is the one outcome
// that breaks the single-writer guarantee, so the service must stop first and
// ask questions later.
func (e *Elector) Run(ctx context.Context, onStarted func(context.Context) error, onStopped func()) error {
	ticker := time.NewTicker(e.cfg.RenewInterval)
	defer ticker.Stop()

	leading := false
	defer func() {
		if leading {
			// A fresh context: ctx is already cancelled on the shutdown
			// path, and releasing is the whole point of being here.
			releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			e.release(releaseCtx)
			onStopped()
		}
	}()

	for {
		held, err := e.tryAcquire(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			// The database is unreachable. A leader that cannot renew
			// must step down before its lease expires elsewhere.
			e.cfg.Logger.Error("leader lease check failed", "err", err)
			held = false
		}

		switch {
		case held && !leading:
			e.cfg.Logger.Info("acquired leadership", "identity", e.cfg.Identity)
			if err := onStarted(ctx); err != nil {
				// Could not take up the role: drop the lease so a
				// healthy replica can, rather than sitting on it.
				e.release(ctx)
				return fmt.Errorf("leader: starting as leader: %w", err)
			}
			leading = true
		case !held && leading:
			e.cfg.Logger.Warn("lost leadership", "identity", e.cfg.Identity)
			leading = false
			onStopped()
		}

		select {
		case <-ticker.C:
		case <-ctx.Done():
			return nil
		}
	}
}
