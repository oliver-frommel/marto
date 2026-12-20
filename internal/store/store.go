package store

import (
	"context"

	"github.com/sarcastic-metal/sarcastic/internal/domain"
)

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
