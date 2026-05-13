package state

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite" // driver registration
)

//go:embed schema.sql
var schemaFS embed.FS

// SQLiteStore implements Store using a local SQLite database in WAL mode.
type SQLiteStore struct {
	db *sql.DB
}

// NewSQLiteStore opens (or creates) the SQLite database at dbPath, enables
// WAL mode, applies the schema, and returns a ready Store.
func NewSQLiteStore(dbPath string) (*SQLiteStore, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// Single writer connection; WAL allows concurrent readers.
	db.SetMaxOpenConns(1)

	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return nil, fmt.Errorf("enable WAL: %w", err)
	}
	if _, err := db.Exec("PRAGMA foreign_keys=ON"); err != nil {
		return nil, fmt.Errorf("enable foreign keys: %w", err)
	}

	s := &SQLiteStore{db: db}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *SQLiteStore) Close() error { return s.db.Close() }

// ── Migration ─────────────────────────────────────────────────────────────────

func (s *SQLiteStore) migrate() error {
	schema, err := schemaFS.ReadFile("schema.sql")
	if err != nil {
		return err
	}
	_, err = s.db.Exec(string(schema))
	return err
}

// ── Networks ──────────────────────────────────────────────────────────────────

func (s *SQLiteStore) CreateNetwork(ctx context.Context, r NetworkRecord) error {
	const q = `
		INSERT INTO networks
			(id, cluster_id, cidr, gateway_ip, dhcp_start, dhcp_end,
			 dns_ip, dns_domain, bridge_name, platform, state, error)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`
	_, err := s.db.ExecContext(ctx, q,
		r.ID, r.ClusterID, r.CIDR, r.GatewayIP, r.DHCPStart, r.DHCPEnd,
		r.DNSIP, r.DNSDomain, r.BridgeName, r.Platform, r.State, r.Error,
	)
	return err
}

func (s *SQLiteStore) GetNetwork(ctx context.Context, id string) (*NetworkRecord, error) {
	const q = `SELECT ` + networkColumns + ` FROM networks WHERE id = ?`
	return scanNetwork(s.db.QueryRowContext(ctx, q, id))
}

func (s *SQLiteStore) GetNetworkByClusterID(ctx context.Context, clusterID string) (*NetworkRecord, error) {
	const q = `SELECT ` + networkColumns + ` FROM networks WHERE cluster_id = ?`
	return scanNetwork(s.db.QueryRowContext(ctx, q, clusterID))
}

func (s *SQLiteStore) ListNetworks(ctx context.Context, f NetworkFilter) ([]NetworkRecord, error) {
	q := `SELECT ` + networkColumns + ` FROM networks WHERE 1=1`
	var args []any
	if f.ClusterID != "" {
		q += " AND cluster_id = ?"
		args = append(args, f.ClusterID)
	}
	if f.State != 0 {
		q += " AND state = ?"
		args = append(args, f.State)
	}
	if f.Platform != 0 {
		q += " AND platform = ?"
		args = append(args, f.Platform)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []NetworkRecord
	for rows.Next() {
		r, err := scanNetwork(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) UpdateNetworkState(ctx context.Context, id string, state int32, errMsg string) error {
	const q = `UPDATE networks SET state = ?, error = ? WHERE id = ?`
	res, err := s.db.ExecContext(ctx, q, state, errMsg, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("network %q not found", id)
	}
	return nil
}

func (s *SQLiteStore) DeleteNetwork(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM networks WHERE id = ?`, id)
	return err
}

// ── Subnet allocator ──────────────────────────────────────────────────────────

// baseSubnet is the starting /24 pool. Subnets are allocated sequentially.
const baseSubnet = "10.100.0.0"

func (s *SQLiteStore) AllocateSubnet(ctx context.Context, networkID string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback() //nolint:errcheck

	// Collect already-allocated bases.
	rows, err := tx.QueryContext(ctx, `SELECT base_addr FROM subnet_allocations`)
	if err != nil {
		return "", err
	}
	used := map[string]bool{}
	for rows.Next() {
		var addr string
		if err := rows.Scan(&addr); err != nil {
			rows.Close()
			return "", err
		}
		used[addr] = true
	}
	rows.Close()

	// Find the next free /24 in 10.100.x.0 space.
	base := net.ParseIP(baseSubnet).To4()
	var chosen string
	for i := 1; i <= 254; i++ {
		candidate := fmt.Sprintf("10.100.%d.0", i)
		if !used[candidate] {
			chosen = candidate
			break
		}
	}
	if chosen == "" {
		return "", errors.New("subnet pool exhausted")
	}
	_ = base // silence unused warning

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO subnet_allocations (base_addr, network_id) VALUES (?, ?)`,
		chosen, networkID,
	); err != nil {
		return "", err
	}
	return chosen, tx.Commit()
}

func (s *SQLiteStore) FreeSubnet(ctx context.Context, networkID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM subnet_allocations WHERE network_id = ?`, networkID)
	return err
}

// ── DHCP leases ───────────────────────────────────────────────────────────────

func (s *SQLiteStore) UpsertLease(ctx context.Context, l LeaseRecord) error {
	const q = `
		INSERT INTO dhcp_leases (network_id, mac_address, ip_address, hostname, expires_at)
		VALUES (?,?,?,?,?)
		ON CONFLICT(network_id, mac_address) DO UPDATE SET
			ip_address = excluded.ip_address,
			hostname   = excluded.hostname,
			expires_at = excluded.expires_at`
	_, err := s.db.ExecContext(ctx, q,
		l.NetworkID, l.MACAddress, l.IPAddress, l.Hostname, l.ExpiresAt)
	return err
}

func (s *SQLiteStore) ListLeases(ctx context.Context, networkID string) ([]LeaseRecord, error) {
	const q = `
		SELECT network_id, mac_address, ip_address, hostname, expires_at
		FROM dhcp_leases WHERE network_id = ?`
	rows, err := s.db.QueryContext(ctx, q, networkID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []LeaseRecord
	for rows.Next() {
		var l LeaseRecord
		if err := rows.Scan(&l.NetworkID, &l.MACAddress, &l.IPAddress, &l.Hostname, &l.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) DeleteLeases(ctx context.Context, networkID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM dhcp_leases WHERE network_id = ?`, networkID)
	return err
}

// ── Helpers ───────────────────────────────────────────────────────────────────

const networkColumns = `
	id, cluster_id, cidr, gateway_ip, dhcp_start, dhcp_end,
	dns_ip, dns_domain, bridge_name, platform, state, error,
	created_at, updated_at`

// scanner is satisfied by both *sql.Row and *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

func scanNetwork(row scanner) (*NetworkRecord, error) {
	var r NetworkRecord
	err := row.Scan(
		&r.ID, &r.ClusterID, &r.CIDR, &r.GatewayIP, &r.DHCPStart, &r.DHCPEnd,
		&r.DNSIP, &r.DNSDomain, &r.BridgeName, &r.Platform, &r.State, &r.Error,
		&r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // not found; callers check for nil
	}
	return &r, err
}
