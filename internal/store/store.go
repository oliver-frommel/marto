package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/sarcastic-metal/sarcastic/internal/domain"
)

// Dialect identifies the SQL backend behind a SQLBacked store.
type Dialect string

const (
	DialectSQLite   Dialect = "sqlite"
	DialectPostgres Dialect = "postgres"
)

// SQLBacked is implemented by SQL-backed stores (SQLite and PostgreSQL) so
// durable workflow engines like River can share the exact same *sql.DB pool
// and ACID transaction boundary.
type SQLBacked interface {
	Store
	DB() *sql.DB
	Dialect() Dialect
}

// SyncClaimer is optionally implemented by multi-replica stores (PostgreSQL)
// to shard periodic power/health sync across replicas using FOR UPDATE SKIP LOCKED.
type SyncClaimer interface {
	ClaimNodesForPowerSync(ctx context.Context, limit int, nextInterval time.Duration) ([]*domain.Node, error)
}

// MediaBlobStore stores small per-node virtual media ISOs (configdrive.iso, boot.iso)
// inside the database so any stateless sarcastic replica can serve them over HTTPS
// with Range support and zero shared-filesystem dependency.
type MediaBlobStore interface {
	SaveNodeMedia(ctx context.Context, nodeUUID, name string, data []byte) error
	GetNodeMedia(ctx context.Context, nodeUUID, name string) ([]byte, error)
	DeleteNodeMedia(ctx context.Context, nodeUUID string) error
}

// NodeFilter filters GET /v1/nodes queries.
type NodeFilter struct {
	ProvisionState domain.ProvisionState
	Maintenance    *bool
	InstanceUUID   string
	Limit          int
	Marker         string
}

// Store is the persistence boundary implemented by memory (Phase 0) and SQLite WAL (Phase 1).
type Store interface {
	// Nodes
	CreateNode(ctx context.Context, node *domain.Node) error
	GetNode(ctx context.Context, ident string) (*domain.Node, error) // UUID or Name
	ListNodes(ctx context.Context, filter NodeFilter) ([]*domain.Node, error)
	UpdateNode(ctx context.Context, node *domain.Node) error
	DeleteNode(ctx context.Context, ident string) error

	// Ports
	CreatePort(ctx context.Context, port *domain.Port) error
	GetPort(ctx context.Context, uuid string) (*domain.Port, error)
	ListPorts(ctx context.Context, nodeUUID string) ([]*domain.Port, error)
	UpdatePort(ctx context.Context, port *domain.Port) error
	DeletePort(ctx context.Context, uuid string) error

	// Inventory, BIOS & Firmware
	SaveInventory(ctx context.Context, nodeUUID string, inv *domain.Inventory) error
	GetInventory(ctx context.Context, nodeUUID string) (*domain.Inventory, error)
	SaveBIOSSettings(ctx context.Context, nodeUUID string, settings []domain.BIOSSetting) error
	GetBIOSSettings(ctx context.Context, nodeUUID string) ([]domain.BIOSSetting, error)
	SaveFirmwareComponents(ctx context.Context, nodeUUID string, components []domain.FirmwareComponent) error
	GetFirmwareComponents(ctx context.Context, nodeUUID string) ([]domain.FirmwareComponent, error)

	Close() error
}
