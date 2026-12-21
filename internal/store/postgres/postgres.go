package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/sarcastic-metal/sarcastic/internal/domain"
	"github.com/sarcastic-metal/sarcastic/internal/store"
)

const schemaV1 = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS nodes (
	uuid TEXT PRIMARY KEY,
	name TEXT UNIQUE,
	instance_uuid TEXT,
	provision_state TEXT NOT NULL,
	maintenance BOOLEAN NOT NULL DEFAULT FALSE,
	next_sync_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	payload JSONB NOT NULL,
	created_at TIMESTAMPTZ NOT NULL,
	updated_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_nodes_provision_state ON nodes(provision_state);
CREATE INDEX IF NOT EXISTS idx_nodes_instance_uuid ON nodes(instance_uuid);
CREATE INDEX IF NOT EXISTS idx_nodes_next_sync_at ON nodes(next_sync_at) WHERE maintenance = FALSE;

CREATE TABLE IF NOT EXISTS ports (
	uuid TEXT PRIMARY KEY,
	node_uuid TEXT NOT NULL REFERENCES nodes(uuid) ON DELETE CASCADE,
	address TEXT NOT NULL UNIQUE,
	payload JSONB NOT NULL,
	created_at TIMESTAMPTZ NOT NULL,
	updated_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_ports_node_uuid ON ports(node_uuid);

CREATE TABLE IF NOT EXISTS node_inventory (
	node_uuid TEXT PRIMARY KEY REFERENCES nodes(uuid) ON DELETE CASCADE,
	payload JSONB NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS node_bios_settings (
	node_uuid TEXT PRIMARY KEY REFERENCES nodes(uuid) ON DELETE CASCADE,
	payload JSONB NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS node_firmware_components (
	node_uuid TEXT PRIMARY KEY REFERENCES nodes(uuid) ON DELETE CASCADE,
	payload JSONB NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS node_media (
	node_uuid TEXT NOT NULL REFERENCES nodes(uuid) ON DELETE CASCADE,
	name TEXT NOT NULL,
	data BYTEA NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (node_uuid, name)
);
`

// Store implements store.SQLBacked and store.SyncClaimer backed by PostgreSQL (pgx/v5 stdlib).
type Store struct {
	db *sql.DB
}

// Open connects to PostgreSQL using pgx/v5's database/sql driver, configures pooling,
// and applies schema migrations.
func Open(ctx context.Context, dsn string) (*Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(30 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	if _, err := db.ExecContext(ctx, schemaV1); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply postgres schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version) VALUES (1) ON CONFLICT DO NOTHING`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("record postgres migration: %w", err)
	}

	return &Store{db: db}, nil
}

func (s *Store) Close() error           { return s.db.Close() }
func (s *Store) DB() *sql.DB            { return s.db }
func (s *Store) Dialect() store.Dialect { return store.DialectPostgres }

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

func pgErrCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func isUniqueViolation(err error) bool {
	return pgErrCode(err) == "23505"
}

func isForeignKeyViolation(err error) bool {
	return pgErrCode(err) == "23503"
}

func (s *Store) CreateNode(ctx context.Context, node *domain.Node) error {
	payload, err := json.Marshal(node)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO nodes (uuid, name, instance_uuid, provision_state, maintenance, payload, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8)`,
		node.UUID,
		nullableString(node.Name),
		nullableStringPtr(node.InstanceUUID),
		string(node.ProvisionState),
		node.Maintenance,
		string(payload),
		node.CreatedAt.UTC(),
		node.UpdatedAt,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return domain.Conflict("node with UUID %s or name %q already exists", node.UUID, node.Name)
		}
		return err
	}
	return nil
}

func (s *Store) GetNode(ctx context.Context, ident string) (*domain.Node, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT payload FROM nodes WHERE uuid = $1 OR name = $1 LIMIT 1`,
		ident,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("node %s could not be found", ident)
	}
	if err != nil {
		return nil, err
	}
	var node domain.Node
	if err := json.Unmarshal(raw, &node); err != nil {
		return nil, err
	}
	return &node, nil
}

func (s *Store) ListNodes(ctx context.Context, filter store.NodeFilter) ([]*domain.Node, error) {
	var where []string
	var args []any
	argIdx := 1

	if filter.Marker != "" {
		where = append(where, fmt.Sprintf("uuid > $%d", argIdx))
		args = append(args, filter.Marker)
		argIdx++
	}
	if filter.ProvisionState != "" {
		where = append(where, fmt.Sprintf("provision_state = $%d", argIdx))
		args = append(args, string(filter.ProvisionState))
		argIdx++
	}
	if filter.Maintenance != nil {
		where = append(where, fmt.Sprintf("maintenance = $%d", argIdx))
		args = append(args, *filter.Maintenance)
		argIdx++
	}
	if filter.InstanceUUID != "" {
		where = append(where, fmt.Sprintf("instance_uuid = $%d", argIdx))
		args = append(args, filter.InstanceUUID)
		argIdx++
	}

	query := "SELECT payload FROM nodes"
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY uuid ASC"
	if filter.Limit > 0 {
		query += fmt.Sprintf(" LIMIT $%d", argIdx)
		args = append(args, filter.Limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	nodes := make([]*domain.Node, 0)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var n domain.Node
		if err := json.Unmarshal(raw, &n); err != nil {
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
		 SET name = $1, instance_uuid = $2, provision_state = $3, maintenance = $4, payload = $5::jsonb, updated_at = $6
		 WHERE uuid = $7`,
		nullableString(node.Name),
		nullableStringPtr(node.InstanceUUID),
		string(node.ProvisionState),
		node.Maintenance,
		string(payload),
		node.UpdatedAt,
		node.UUID,
	)
	if err != nil {
		if isUniqueViolation(err) {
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
	res, err := s.db.ExecContext(ctx, `DELETE FROM nodes WHERE uuid = $1 OR name = $1`, ident)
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

// ClaimNodesForPowerSync atomically claims a shard of non-maintenance nodes due
// for power/health sync using FOR UPDATE SKIP LOCKED so multiple sarcastic replicas
// never poll the same Dell iDRAC concurrently.
func (s *Store) ClaimNodesForPowerSync(ctx context.Context, limit int, nextInterval time.Duration) ([]*domain.Node, error) {
	if limit <= 0 {
		limit = 50
	}
	if nextInterval <= 0 {
		nextInterval = 60 * time.Second
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		WITH due AS (
			SELECT uuid
			FROM nodes
			WHERE maintenance = FALSE
			  AND provision_state != 'enroll'
			  AND next_sync_at <= NOW()
			ORDER BY next_sync_at ASC
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE nodes n
		SET next_sync_at = NOW() + ($2 * INTERVAL '1 millisecond')
		FROM due
		WHERE n.uuid = due.uuid
		RETURNING n.payload
	`, limit, nextInterval.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	claimed := make([]*domain.Node, 0, limit)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var n domain.Node
		if err := json.Unmarshal(raw, &n); err != nil {
			return nil, err
		}
		claimed = append(claimed, &n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return claimed, nil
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
		 VALUES ($1, $2, $3, $4::jsonb, $5, $6)`,
		cp.UUID, cp.NodeUUID, cp.Address, string(payload), cp.CreatedAt.UTC(), cp.UpdatedAt,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return domain.Conflict("port with UUID %s or MAC %s already exists", cp.UUID, cp.Address)
		}
		if isForeignKeyViolation(err) {
			return domain.NotFound("node %s could not be found", cp.NodeUUID)
		}
		return err
	}
	return nil
}

func (s *Store) GetPort(ctx context.Context, uuid string) (*domain.Port, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM ports WHERE uuid = $1`, uuid).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("port %s could not be found", uuid)
	}
	if err != nil {
		return nil, err
	}
	var p domain.Port
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Store) ListPorts(ctx context.Context, nodeUUID string) ([]*domain.Port, error) {
	query := "SELECT payload FROM ports"
	var args []any
	if nodeUUID != "" {
		query += " WHERE node_uuid = $1"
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
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var p domain.Port
		if err := json.Unmarshal(raw, &p); err != nil {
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
		`UPDATE ports SET node_uuid = $1, address = $2, payload = $3::jsonb, updated_at = $4 WHERE uuid = $5`,
		cp.NodeUUID, cp.Address, string(payload), cp.UpdatedAt, cp.UUID,
	)
	if err != nil {
		if isUniqueViolation(err) {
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
	res, err := s.db.ExecContext(ctx, `DELETE FROM ports WHERE uuid = $1`, uuid)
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
		 VALUES ($1, $2::jsonb, NOW())
		 ON CONFLICT(node_uuid) DO UPDATE SET payload = EXCLUDED.payload, updated_at = NOW()`,
		nodeUUID, string(payload),
	)
	return err
}

func (s *Store) GetInventory(ctx context.Context, nodeUUID string) (*domain.Inventory, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM node_inventory WHERE node_uuid = $1`, nodeUUID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("inventory for node %s not found", nodeUUID)
	}
	if err != nil {
		return nil, err
	}
	var inv domain.Inventory
	if err := json.Unmarshal(raw, &inv); err != nil {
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
		 VALUES ($1, $2::jsonb, NOW())
		 ON CONFLICT(node_uuid) DO UPDATE SET payload = EXCLUDED.payload, updated_at = NOW()`,
		nodeUUID, string(payload),
	)
	return err
}

func (s *Store) GetBIOSSettings(ctx context.Context, nodeUUID string) ([]domain.BIOSSetting, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM node_bios_settings WHERE node_uuid = $1`, nodeUUID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []domain.BIOSSetting{}, nil
	}
	if err != nil {
		return nil, err
	}
	var settings []domain.BIOSSetting
	if err := json.Unmarshal(raw, &settings); err != nil {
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
		 VALUES ($1, $2::jsonb, NOW())
		 ON CONFLICT(node_uuid) DO UPDATE SET payload = EXCLUDED.payload, updated_at = NOW()`,
		nodeUUID, string(payload),
	)
	return err
}

func (s *Store) GetFirmwareComponents(ctx context.Context, nodeUUID string) ([]domain.FirmwareComponent, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM node_firmware_components WHERE node_uuid = $1`, nodeUUID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []domain.FirmwareComponent{}, nil
	}
	if err != nil {
		return nil, err
	}
	var comps []domain.FirmwareComponent
	if err := json.Unmarshal(raw, &comps); err != nil {
		return nil, err
	}
	return comps, nil
}

func (s *Store) SaveNodeMedia(ctx context.Context, nodeUUID, name string, data []byte) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO node_media (node_uuid, name, data, updated_at)
		 VALUES ($1, $2, $3, NOW())
		 ON CONFLICT(node_uuid, name) DO UPDATE SET data = EXCLUDED.data, updated_at = NOW()`,
		nodeUUID, name, data,
	)
	return err
}

func (s *Store) GetNodeMedia(ctx context.Context, nodeUUID, name string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT data FROM node_media WHERE node_uuid = $1 AND name = $2`,
		nodeUUID, name,
	).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.NotFound("media %s for node %s not found", name, nodeUUID)
	}
	return data, err
}

func (s *Store) DeleteNodeMedia(ctx context.Context, nodeUUID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM node_media WHERE node_uuid = $1`, nodeUUID)
	return err
}
