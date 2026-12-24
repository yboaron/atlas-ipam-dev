package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	// Registers the pure-Go "sqlite" driver.
	_ "modernc.org/sqlite"
)

type sqliteDialect struct{}

func (sqliteDialect) name() string { return "sqlite" }

// rebind is the identity: the queries are already written in SQLite's
// placeholder style.
func (sqliteDialect) rebind(query string) string { return query }

func (sqliteDialect) isConflict(err error) bool {
	var se *sqlite.Error
	if errors.As(err, &se) {
		c := se.Code()
		return c == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY ||
			c == sqlite3.SQLITE_CONSTRAINT_UNIQUE ||
			c == sqlite3.SQLITE_CONSTRAINT
	}
	return false
}

// lockSchema is a no-op: a SQLite database is opened by one process, which
// has nothing to race against.
func (sqliteDialect) lockSchema(context.Context, *sql.DB) (func(), error) {
	return func() {}, nil
}

// OpenSQLite opens (creating if needed) the database at path. Use ":memory:"
// for an ephemeral database.
//
// SQLite is the single-node store: it cannot be shared between replicas, so a
// highly available deployment wants OpenPostgres instead.
func OpenSQLite(path string) (Store, error) {
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	if path == ":memory:" {
		dsn = "file::memory:?_pragma=foreign_keys(1)"
	} else {
		dsn += "&_pragma=journal_mode(WAL)"
	}
	// A single connection serialises access, which keeps ":memory:" coherent
	// and is plenty for one node.
	s, err := openSQL("sqlite", dsn, sqliteDialect{}, 1)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	return s, nil
}
