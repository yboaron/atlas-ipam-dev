package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lib/pq"

	// Registers the "postgres" driver.
	_ "github.com/lib/pq"
)

// uniqueViolation is PostgreSQL's SQLSTATE for a unique constraint breach,
// which the Store contract surfaces as ErrConflict.
const uniqueViolation = "23505"

type postgresDialect struct{}

func (postgresDialect) name() string { return "postgres" }

// rebind rewrites the "?" placeholders the shared queries are written with
// into PostgreSQL's $1, $2, ... form.
//
// The queries are all literals in this package and none of them contain a
// "?" inside a string literal, so a straight positional substitution is
// sufficient and keeps the shared SQL readable in one dialect rather than
// the lowest common denominator.
func (postgresDialect) rebind(query string) string {
	var b strings.Builder
	b.Grow(len(query) + 8)
	n := 0
	for i := 0; i < len(query); i++ {
		if query[i] != '?' {
			b.WriteByte(query[i])
			continue
		}
		n++
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(n))
	}
	return b.String()
}

func (postgresDialect) isConflict(err error) bool {
	var pe *pq.Error
	if errors.As(err, &pe) {
		return string(pe.Code) == uniqueViolation
	}
	return false
}

// schemaLockKey is an arbitrary but fixed key for the schema advisory lock.
// Advisory locks share one namespace per database, so the value only has to
// differ from anything else that locks this database.
const schemaLockKey = 0x61746c61 // "atla"

// lockSchema takes a session-level advisory lock so that only one replica
// applies the schema at a time.
//
// The wait is deliberate rather than a try-lock: a replica that loses the
// race should block until the winner has finished creating the tables and
// then find them present, not give up and crash.
func (postgresDialect) lockSchema(ctx context.Context, db *sql.DB) (func(), error) {
	// A dedicated connection: advisory locks are held by the session, and a
	// pooled *sql.DB could hand the unlock to a different one.
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, schemaLockKey); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return func() {
		// Closing the connection releases the lock on its own; unlocking
		// first just returns it to the pool clean.
		_, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, schemaLockKey)
		_ = conn.Close()
	}, nil
}

// WithPostgresSchemaLock runs fn while holding the schema advisory lock, for
// callers outside this package that create their own tables in the same
// database (the leader lease). Sharing one lock key means all schema
// creation across the process is serialised against every other replica,
// which is the point: CREATE TABLE IF NOT EXISTS cannot do it alone.
func WithPostgresSchemaLock(ctx context.Context, db *sql.DB, fn func(context.Context) error) error {
	unlock, err := postgresDialect{}.lockSchema(ctx, db)
	if err != nil {
		return fmt.Errorf("lock postgres schema: %w", err)
	}
	defer unlock()
	return fn(ctx)
}

// OpenPostgres connects to PostgreSQL and ensures the schema exists.
//
// This is the store a highly available deployment uses: unlike SQLite it is
// shared, so a standby replica that takes over sees the allocations the
// previous leader wrote. It does not by itself make atlas safe to run
// active/active -- the allocator keeps its free-address state in memory, so
// exactly one replica may serve writes at a time -- see the leader election
// in cmd/ipam-server.
func OpenPostgres(dsn string) (Store, error) {
	// Small pool: writes are serialised by the service's own mutex, and
	// only the leader writes, so the pool exists for read concurrency and
	// to survive a dropped connection rather than for throughput.
	s, err := openSQL("postgres", dsn, postgresDialect{}, 8)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	return s, nil
}
