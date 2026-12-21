package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/sarcastic-metal/sarcastic/internal/domain"
	"github.com/sarcastic-metal/sarcastic/internal/store"
)

const schemaV1 = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS nodes (
	uuid TEXT PRIMARY KEY,
	name TEXT UNIQUE,
	instance_uuid TEXT,
	provision_state TEXT NOT NULL,
	maintenance INTEGER NOT NULL DEFAULT 0,
	payload JSON NOT NULL,
	created_at DATETIME NOT NULL,
	updated_at DATETIME
);

CREATE INDEX IF NOT EXISTS idx_nodes_provision_state ON nodes(provision_state);
CREATE INDEX IF NOT EXISTS idx_nodes_instance_uuid ON nodes(instance_uuid);

CREATE TABLE IF NOT EXISTS ports (
	uuid TEXT PRIMARY KEY,
	node_uuid TEXT NOT NULL REFERENCES nodes(uuid) ON DELETE CASCADE,
	address TEXT NOT NULL UNIQUE,
	payload JSON NOT NULL,
	created_at DATETIME NOT NULL,
	updated_at DATETIME
);

CREATE INDEX IF NOT EXISTS idx_ports_node_uuid ON ports(node_uuid);

CREATE TABLE IF NOT EXISTS node_inventory (
	node_uuid TEXT PRIMARY KEY REFERENCES nodes(uuid) ON DELETE CASCADE,
	payload JSON NOT NULL,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS node_bios_settings (
	node_uuid TEXT PRIMARY KEY REFERENCES nodes(uuid) ON DELETE CASCADE,
	payload JSON NOT NULL,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS node_firmware_components (
	node_uuid TEXT PRIMARY KEY REFERENCES nodes(uuid) ON DELETE CASCADE,
	payload JSON NOT NULL,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS node_media (
	node_uuid TEXT NOT NULL REFERENCES nodes(uuid) ON DELETE CASCADE,
	name TEXT NOT NULL,
	data BLOB NOT NULL,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (node_uuid, name)
);
`

// Store implements store.Store backed by pure-Go SQLite in WAL mode.
type Store struct {
	db *sql.DB
}

// Open opens (or creates) a SQLite database at dsn (e.g., "sarcastic.db" or ":memory:")
// and applies pragmas and schema migrations.
func Open(dsn string) (*Store, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", dsn, err)
	}
	// SQLite handles concurrent readers well in WAL mode, while serializing writers
	// cleanly through a single pooled connection avoids SQLITE_BUSY under contention.
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA foreign_keys = ON;",
		"PRAGMA busy_timeout = 5000;",
	}
	if dsn != ":memory:" && !strings.Contains(dsn, "mode=memory") {
		pragmas = append(pragmas, "PRAGMA journal_mode = WAL;", "PRAGMA synchronous = NORMAL;")
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("apply pragma %q: %w", p, err)
		}
	}

	if _, err := db.Exec(schemaV1); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply sqlite schema: %w", err)
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO schema_migrations(version) VALUES (1)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("record migration version: %w", err)
	}

	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

// DB exposes the underlying *sql.DB so River (riversqlite) shares the same
// single-writer connection pool and transaction boundary.
func (s *Store) DB() *sql.DB {
	return s.db
}

// Dialect identifies this store as SQLite.
func (s *Store) Dialect() store.Dialect {
	return store.DialectSQLite
}

func nullableString(val string) any {
	if val == "" {
		return nil
	}
	return val
}

func nullableStringPtr(val *string) any {
	if val == nil || *val == "" {
		return nil
	}
	return *val
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isUniqueConstraint(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "PRIMARY KEY constraint failed")
}

func isForeignKeyConstraint(err error) bool {
	return err != nil && strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}

func (s *Store) CreateNode(ctx context.Context, node *domain.Node) error {
	payload, err := json.Marshal(node)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO nodes (uuid, name, instance_uuid, provision_state, maintenance, payload, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		node.UUID,
		nullableString(node.Name),
		nullableStringPtr(node.InstanceUUID),
		string(node.ProvisionState),
		boolToInt(node.Maintenance),
		string(payload),
		node.CreatedAt.UTC(),
		node.UpdatedAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return domain.Conflict("node with UUID %s or name %q already exists", node.UUID, node.Name)
		}
		return err
	}
	return nil
}

func (s *Store) GetNode(ctx context.Context, ident string) (*domain.Node, error) {
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT payload FROM nodes WHERE uuid = ? OR name = ? LIMIT 1`,
		ident, ident,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("node %s could not be found", ident)
	}
	if err != nil {
		return nil, err
	}
	var node domain.Node
	if err := json.Unmarshal([]byte(raw), &node); err != nil {
		return nil, err
	}
	return &node, nil
}

func (s *Store) ListNodes(ctx context.Context, filter store.NodeFilter) ([]*domain.Node, error) {
	var where []string
	var args []any

	if filter.Marker != "" {
		where = append(where, "uuid > ?")
		args = append(args, filter.Marker)
	}
	if filter.ProvisionState != "" {
		where = append(where, "provision_state = ?")
		args = append(args, string(filter.ProvisionState))
	}
	if filter.Maintenance != nil {
		where = append(where, "maintenance = ?")
		args = append(args, boolToInt(*filter.Maintenance))
	}
	if filter.InstanceUUID != "" {
		where = append(where, "instance_uuid = ?")
		args = append(args, filter.InstanceUUID)
	}

	query := "SELECT payload FROM nodes"
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY uuid ASC"
	if filter.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, filter.Limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	nodes := make([]*domain.Node, 0)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var n domain.Node
		if err := json.Unmarshal([]byte(raw), &n); err != nil {
			return nil, err
		}
		nodes = append(nodes, &n)
	}
	return nodes, rows.Err()
}

func (s *Store) UpdateNode(ctx context.Context, node *domain.Node) error {
	payload, err := json.Marshal(node)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE nodes
		 SET name = ?, instance_uuid = ?, provision_state = ?, maintenance = ?, payload = ?, updated_at = ?
		 WHERE uuid = ?`,
		nullableString(node.Name),
		nullableStringPtr(node.InstanceUUID),
		string(node.ProvisionState),
		boolToInt(node.Maintenance),
		string(payload),
		node.UpdatedAt,
		node.UUID,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return domain.Conflict("node with name %q already exists", node.Name)
		}
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return domain.NotFound("node %s could not be found", node.UUID)
	}
	return nil
}

func (s *Store) DeleteNode(ctx context.Context, ident string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM nodes WHERE uuid = ? OR name = ?`, ident, ident)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return domain.NotFound("node %s could not be found", ident)
	}
	return nil
}

func (s *Store) CreatePort(ctx context.Context, port *domain.Port) error {
	cp := *port
	cp.Address = strings.ToLower(cp.Address)
	payload, err := json.Marshal(&cp)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO ports (uuid, node_uuid, address, payload, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		cp.UUID, cp.NodeUUID, cp.Address, string(payload), cp.CreatedAt.UTC(), cp.UpdatedAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return domain.Conflict("port with UUID %s or MAC %s already exists", cp.UUID, cp.Address)
		}
		if isForeignKeyConstraint(err) {
			return domain.NotFound("node %s could not be found", cp.NodeUUID)
		}
		return err
	}
	return nil
}

func (s *Store) GetPort(ctx context.Context, uuid string) (*domain.Port, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM ports WHERE uuid = ?`, uuid).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("port %s could not be found", uuid)
	}
	if err != nil {
		return nil, err
	}
	var p domain.Port
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Store) ListPorts(ctx context.Context, nodeUUID string) ([]*domain.Port, error) {
	query := "SELECT payload FROM ports"
	var args []any
	if nodeUUID != "" {
		query += " WHERE node_uuid = ?"
		args = append(args, nodeUUID)
	}
	query += " ORDER BY uuid ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ports := make([]*domain.Port, 0)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var p domain.Port
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, err
		}
		ports = append(ports, &p)
	}
	return ports, rows.Err()
}

func (s *Store) UpdatePort(ctx context.Context, port *domain.Port) error {
	cp := *port
	cp.Address = strings.ToLower(cp.Address)
	payload, err := json.Marshal(&cp)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE ports SET node_uuid = ?, address = ?, payload = ?, updated_at = ? WHERE uuid = ?`,
		cp.NodeUUID, cp.Address, string(payload), cp.UpdatedAt, cp.UUID,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return domain.Conflict("port with MAC %s already exists", cp.Address)
		}
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return domain.NotFound("port %s could not be found", cp.UUID)
	}
	return nil
}

func (s *Store) DeletePort(ctx context.Context, uuid string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM ports WHERE uuid = ?`, uuid)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return domain.NotFound("port %s could not be found", uuid)
	}
	return nil
}

func (s *Store) SaveInventory(ctx context.Context, nodeUUID string, inv *domain.Inventory) error {
	payload, err := json.Marshal(inv)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO node_inventory (node_uuid, payload, updated_at)
		 VALUES (?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(node_uuid) DO UPDATE SET payload = excluded.payload, updated_at = CURRENT_TIMESTAMP`,
		nodeUUID, string(payload),
	)
	return err
}

func (s *Store) GetInventory(ctx context.Context, nodeUUID string) (*domain.Inventory, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM node_inventory WHERE node_uuid = ?`, nodeUUID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("inventory for node %s not found", nodeUUID)
	}
	if err != nil {
		return nil, err
	}
	var inv domain.Inventory
	if err := json.Unmarshal([]byte(raw), &inv); err != nil {
		return nil, err
	}
	return &inv, nil
}

func (s *Store) SaveBIOSSettings(ctx context.Context, nodeUUID string, settings []domain.BIOSSetting) error {
	payload, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO node_bios_settings (node_uuid, payload, updated_at)
		 VALUES (?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(node_uuid) DO UPDATE SET payload = excluded.payload, updated_at = CURRENT_TIMESTAMP`,
		nodeUUID, string(payload),
	)
	return err
}

func (s *Store) GetBIOSSettings(ctx context.Context, nodeUUID string) ([]domain.BIOSSetting, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM node_bios_settings WHERE node_uuid = ?`, nodeUUID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []domain.BIOSSetting{}, nil
	}
	if err != nil {
		return nil, err
	}
	var settings []domain.BIOSSetting
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return nil, err
	}
	return settings, nil
}

func (s *Store) SaveFirmwareComponents(ctx context.Context, nodeUUID string, components []domain.FirmwareComponent) error {
	payload, err := json.Marshal(components)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO node_firmware_components (node_uuid, payload, updated_at)
		 VALUES (?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(node_uuid) DO UPDATE SET payload = excluded.payload, updated_at = CURRENT_TIMESTAMP`,
		nodeUUID, string(payload),
	)
	return err
}

func (s *Store) GetFirmwareComponents(ctx context.Context, nodeUUID string) ([]domain.FirmwareComponent, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM node_firmware_components WHERE node_uuid = ?`, nodeUUID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []domain.FirmwareComponent{}, nil
	}
	if err != nil {
		return nil, err
	}
	var comps []domain.FirmwareComponent
	if err := json.Unmarshal([]byte(raw), &comps); err != nil {
		return nil, err
	}
	return comps, nil
}

func (s *Store) SaveNodeMedia(ctx context.Context, nodeUUID, name string, data []byte) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO node_media (node_uuid, name, data, updated_at)
		 VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(node_uuid, name) DO UPDATE SET data = excluded.data, updated_at = CURRENT_TIMESTAMP`,
		nodeUUID, name, data,
	)
	return err
}

func (s *Store) GetNodeMedia(ctx context.Context, nodeUUID, name string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT data FROM node_media WHERE node_uuid = ? AND name = ?`,
		nodeUUID, name,
	).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("media %s for node %s not found", name, nodeUUID)
	}
	return data, err
}

func (s *Store) DeleteNodeMedia(ctx context.Context, nodeUUID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM node_media WHERE node_uuid = ?`, nodeUUID)
	return err
}
