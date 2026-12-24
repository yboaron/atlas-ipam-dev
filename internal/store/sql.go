package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// dialect is the only thing that differs between the SQL backends. Both
// speak the same schema and the same queries; keeping them one
// implementation behind this interface is what stops a fix landing in one
// backend and not the other.
type dialect interface {
	// name identifies the backend in errors.
	name() string
	// rebind rewrites the "?" placeholders the queries are written with
	// into whatever the driver expects.
	rebind(query string) string
	// isConflict reports whether err is a uniqueness violation, which the
	// Store contract surfaces as ErrConflict.
	isConflict(err error) bool
	// lockSchema serialises schema creation across processes and returns the
	// matching unlock. "CREATE TABLE IF NOT EXISTS" is not atomic against
	// another connection running it at the same instant: the existence check
	// and the catalogue insert are separate steps, so two replicas starting
	// together -- exactly what a Deployment does -- can both decide to create
	// and the loser dies on a duplicate-key error from the system catalogue.
	lockSchema(ctx context.Context, db *sql.DB) (func(), error)
}

const schema = `
CREATE TABLE IF NOT EXISTS pools (
	network TEXT PRIMARY KEY,
	spec    TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS allocations (
	id      TEXT PRIMARY KEY,
	network TEXT NOT NULL,
	owner   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS allocations_owner ON allocations(network, owner);
CREATE TABLE IF NOT EXISTS alloc_ips (
	network  TEXT NOT NULL,
	ip       TEXT NOT NULL,
	alloc_id TEXT NOT NULL REFERENCES allocations(id) ON DELETE CASCADE,
	PRIMARY KEY (network, ip)
);
CREATE INDEX IF NOT EXISTS alloc_ips_alloc ON alloc_ips(alloc_id);
CREATE TABLE IF NOT EXISTS alloc_refs (
	network      TEXT NOT NULL,
	cluster      TEXT NOT NULL,
	workload_id  TEXT NOT NULL,
	alloc_id     TEXT NOT NULL REFERENCES allocations(id) ON DELETE CASCADE,
	allocated_at TEXT NOT NULL,
	PRIMARY KEY (network, cluster, workload_id)
);
CREATE INDEX IF NOT EXISTS alloc_refs_alloc ON alloc_refs(alloc_id);
`

// sqlStore is the shared implementation of Store over database/sql. The
// concrete backends differ only by dialect; see OpenSQLite and OpenPostgres.
type sqlStore struct {
	db *sql.DB
	d  dialect
}

var _ Store = (*sqlStore)(nil)

// openSQL opens a database and applies the schema. maxConns bounds the pool;
// SQLite needs exactly one for ":memory:" to stay coherent.
func openSQL(driver, dsn string, d dialect, maxConns int) (*sqlStore, error) {
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)

	ctx := context.Background()
	unlock, err := d.lockSchema(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("lock %s schema: %w", d.name(), err)
	}
	for _, stmt := range schemaStatements() {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			unlock()
			_ = db.Close()
			return nil, fmt.Errorf("init %s schema: %w", d.name(), err)
		}
	}
	unlock()
	return &sqlStore{db: db, d: d}, nil
}

// schemaStatements splits the schema so it can be applied one statement at a
// time: lib/pq refuses multiple statements in a single Exec when the
// extended query protocol is in play, while SQLite is happy either way.
func schemaStatements() []string {
	var out []string
	for _, stmt := range strings.Split(schema, ";") {
		if s := strings.TrimSpace(stmt); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Close implements Store.
func (s *sqlStore) Close() error { return s.db.Close() }

type poolSpec struct {
	Subnets        []string `json:"subnets"`
	ExcludeIPs     []string `json:"exclude_ips"`
	ExcludeSubnets []string `json:"exclude_subnets"`
	Clusters       []string `json:"clusters"`
}

// ListPools implements Store.
func (s *sqlStore) ListPools(ctx context.Context) ([]Pool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT network, spec FROM pools ORDER BY network`)
	if err != nil {
		return nil, fmt.Errorf("list pools: %w", err)
	}
	defer rows.Close()
	var out []Pool
	for rows.Next() {
		var n, spec string
		if err := rows.Scan(&n, &spec); err != nil {
			return nil, fmt.Errorf("scan pool: %w", err)
		}
		p, err := decodePool(n, spec)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func decodePool(network, spec string) (Pool, error) {
	var ps poolSpec
	if err := json.Unmarshal([]byte(spec), &ps); err != nil {
		return Pool{}, fmt.Errorf("decode pool %q: %w", network, err)
	}
	return Pool{Network: network, Subnets: ps.Subnets, ExcludeIPs: ps.ExcludeIPs, ExcludeSubnets: ps.ExcludeSubnets, Clusters: ps.Clusters}, nil
}

// GetPool implements Store.
func (s *sqlStore) GetPool(ctx context.Context, network string) (Pool, error) {
	var spec string
	err := s.db.QueryRowContext(ctx, s.d.rebind(`SELECT spec FROM pools WHERE network=?`), network).Scan(&spec)
	if errors.Is(err, sql.ErrNoRows) {
		return Pool{}, ErrNotFound
	}
	if err != nil {
		return Pool{}, fmt.Errorf("get pool %q: %w", network, err)
	}
	return decodePool(network, spec)
}

// SavePool implements Store.
func (s *sqlStore) SavePool(ctx context.Context, p Pool) error {
	b, err := json.Marshal(poolSpec{Subnets: p.Subnets, ExcludeIPs: p.ExcludeIPs, ExcludeSubnets: p.ExcludeSubnets, Clusters: p.Clusters})
	if err != nil {
		return fmt.Errorf("encode pool: %w", err)
	}
	_, err = s.db.ExecContext(ctx, s.d.rebind(`INSERT INTO pools(network, spec) VALUES(?,?)
		ON CONFLICT(network) DO UPDATE SET spec=excluded.spec`), p.Network, string(b))
	if err != nil {
		return fmt.Errorf("save pool %q: %w", p.Network, err)
	}
	return nil
}

// DeletePool implements Store.
func (s *sqlStore) DeletePool(ctx context.Context, network string) error {
	if _, err := s.db.ExecContext(ctx, s.d.rebind(`DELETE FROM pools WHERE network=?`), network); err != nil {
		return fmt.Errorf("delete pool %q: %w", network, err)
	}
	return nil
}

type queryer interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

func loadAllocation(ctx context.Context, d dialect, q queryer, id string) (Allocation, error) {
	var a Allocation
	err := q.QueryRowContext(ctx, d.rebind(`SELECT id, network, owner FROM allocations WHERE id=?`), id).Scan(&a.ID, &a.Network, &a.Owner)
	if errors.Is(err, sql.ErrNoRows) {
		return Allocation{}, ErrNotFound
	}
	if err != nil {
		return Allocation{}, fmt.Errorf("load allocation %q: %w", id, err)
	}
	rows, err := q.QueryContext(ctx, d.rebind(`SELECT ip FROM alloc_ips WHERE alloc_id=? ORDER BY ip`), id)
	if err != nil {
		return Allocation{}, fmt.Errorf("load ips: %w", err)
	}
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			rows.Close()
			return Allocation{}, fmt.Errorf("scan ip: %w", err)
		}
		a.IPs = append(a.IPs, ip)
	}
	if err := rows.Close(); err != nil {
		return Allocation{}, err
	}
	rows, err = q.QueryContext(ctx, d.rebind(`SELECT cluster, workload_id, allocated_at FROM alloc_refs WHERE alloc_id=? ORDER BY allocated_at, cluster`), id)
	if err != nil {
		return Allocation{}, fmt.Errorf("load refs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r Reference
		var ts string
		if err := rows.Scan(&r.Cluster, &r.WorkloadID, &ts); err != nil {
			return Allocation{}, fmt.Errorf("scan ref: %w", err)
		}
		if r.AllocatedAt, err = time.Parse(time.RFC3339Nano, ts); err != nil {
			return Allocation{}, fmt.Errorf("parse allocated_at: %w", err)
		}
		a.References = append(a.References, r)
	}
	return a, rows.Err()
}

func (s *sqlStore) idsQuery(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, s.d.rebind(q), args...)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *sqlStore) loadAll(ctx context.Context, ids []string) ([]Allocation, error) {
	out := make([]Allocation, 0, len(ids))
	for _, id := range ids {
		a, err := loadAllocation(ctx, s.d, s.db, id)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func (s *sqlStore) one(ctx context.Context, q string, args ...any) (Allocation, error) {
	ids, err := s.idsQuery(ctx, q, args...)
	if err != nil {
		return Allocation{}, err
	}
	if len(ids) == 0 {
		return Allocation{}, ErrNotFound
	}
	return loadAllocation(ctx, s.d, s.db, ids[0])
}

// GetAllocationByRef implements Store.
func (s *sqlStore) GetAllocationByRef(ctx context.Context, network, cluster, workloadID string) (Allocation, error) {
	return s.one(ctx, `SELECT alloc_id FROM alloc_refs WHERE network=? AND cluster=? AND workload_id=?`, network, cluster, workloadID)
}

// FindAllocationByIP implements Store.
func (s *sqlStore) FindAllocationByIP(ctx context.Context, network, ip string) (Allocation, error) {
	return s.one(ctx, `SELECT alloc_id FROM alloc_ips WHERE network=? AND ip=?`, network, ip)
}

// FindAllocationsByOwner implements Store.
func (s *sqlStore) FindAllocationsByOwner(ctx context.Context, network, owner string) ([]Allocation, error) {
	if owner == "" {
		return nil, nil
	}
	ids, err := s.idsQuery(ctx, `SELECT id FROM allocations WHERE network=? AND owner=? ORDER BY id`, network, owner)
	if err != nil {
		return nil, err
	}
	return s.loadAll(ctx, ids)
}

// ListAllocationsByCluster implements Store.
func (s *sqlStore) ListAllocationsByCluster(ctx context.Context, network, cluster, after string, limit int) ([]Allocation, error) {
	q := `SELECT alloc_id FROM alloc_refs WHERE network=? AND cluster=? AND workload_id > ? ORDER BY workload_id`
	args := []any{network, cluster, after}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	ids, err := s.idsQuery(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return s.loadAll(ctx, ids)
}

// CountAllocationsByCluster implements Store.
func (s *sqlStore) CountAllocationsByCluster(ctx context.Context, network, cluster string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, s.d.rebind(`SELECT COUNT(*) FROM alloc_refs WHERE network=? AND cluster=?`), network, cluster).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count allocations: %w", err)
	}
	return n, nil
}

// ListAllocations implements Store.
func (s *sqlStore) ListAllocations(ctx context.Context, network string) ([]Allocation, error) {
	ids, err := s.idsQuery(ctx, `SELECT id FROM allocations WHERE network=? ORDER BY id`, network)
	if err != nil {
		return nil, err
	}
	return s.loadAll(ctx, ids)
}

// SaveAllocation implements Store.
func (s *sqlStore) SaveAllocation(ctx context.Context, a Allocation) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	wrap := func(what string, err error) error {
		if s.d.isConflict(err) {
			return fmt.Errorf("%s: %w", what, ErrConflict)
		}
		return fmt.Errorf("%s: %w", what, err)
	}
	if _, err = tx.ExecContext(ctx, s.d.rebind(`INSERT INTO allocations(id, network, owner) VALUES(?,?,?)
		ON CONFLICT(id) DO UPDATE SET owner=excluded.owner`), a.ID, a.Network, a.Owner); err != nil {
		return wrap("save allocation", err)
	}
	if _, err = tx.ExecContext(ctx, s.d.rebind(`DELETE FROM alloc_ips WHERE alloc_id=?`), a.ID); err != nil {
		return wrap("clear ips", err)
	}
	if _, err = tx.ExecContext(ctx, s.d.rebind(`DELETE FROM alloc_refs WHERE alloc_id=?`), a.ID); err != nil {
		return wrap("clear refs", err)
	}
	ips := append([]string(nil), a.IPs...)
	sort.Strings(ips)
	for _, ip := range ips {
		if _, err = tx.ExecContext(ctx, s.d.rebind(`INSERT INTO alloc_ips(network, ip, alloc_id) VALUES(?,?,?)`), a.Network, ip, a.ID); err != nil {
			return wrap("insert ip "+ip, err)
		}
	}
	for _, r := range a.References {
		if _, err = tx.ExecContext(ctx, s.d.rebind(`INSERT INTO alloc_refs(network, cluster, workload_id, alloc_id, allocated_at) VALUES(?,?,?,?,?)`),
			a.Network, r.Cluster, r.WorkloadID, a.ID, r.AllocatedAt.UTC().Format(time.RFC3339Nano)); err != nil {
			return wrap("insert reference", err)
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// DeleteAllocation implements Store.
func (s *sqlStore) DeleteAllocation(ctx context.Context, network, id string) error {
	if _, err := s.db.ExecContext(ctx, s.d.rebind(`DELETE FROM allocations WHERE id=? AND network=?`), id, network); err != nil {
		return fmt.Errorf("delete allocation: %w", err)
	}
	return nil
}
