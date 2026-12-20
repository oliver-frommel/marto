package sqlite_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/sarcastic-metal/sarcastic/internal/domain"
	"github.com/sarcastic-metal/sarcastic/internal/store"
	"github.com/sarcastic-metal/sarcastic/internal/store/sqlite"
)

func TestSQLiteWALPersistenceAndCascade(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "sarcastic.db")

	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%s): %v", dbPath, err)
	}

	node := &domain.Node{
		UUID:           "11111111-1111-4111-8111-111111111111",
		Name:           "dell-r650-01",
		Driver:         "idrac-redfish",
		DriverInfo:     map[string]any{"redfish_address": "https://10.0.0.11"},
		ProvisionState: domain.StateManageable,
		Health:         domain.HealthOK,
		CreatedAt:      time.Now().UTC(),
	}
	if err := st.CreateNode(ctx, node); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	// Duplicate name must fail with ErrConflict
	if err := st.CreateNode(ctx, &domain.Node{
		UUID:           "22222222-2222-4222-8222-222222222222",
		Name:           "dell-r650-01",
		Driver:         "idrac-redfish",
		ProvisionState: domain.StateEnroll,
		CreatedAt:      time.Now().UTC(),
	}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict on duplicate name, got %v", err)
	}

	// Port + Inventory + BIOS + Firmware
	port := &domain.Port{
		UUID:      "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		NodeUUID:  node.UUID,
		Address:   "AA:BB:CC:DD:EE:01",
		CreatedAt: time.Now().UTC(),
	}
	if err := st.CreatePort(ctx, port); err != nil {
		t.Fatalf("CreatePort: %v", err)
	}
	if err := st.SaveInventory(ctx, node.UUID, &domain.Inventory{
		Inventory:  map[string]any{"cpu": map[string]any{"count": 64}},
		PluginData: map[string]any{},
	}); err != nil {
		t.Fatalf("SaveInventory: %v", err)
	}
	if err := st.SaveBIOSSettings(ctx, node.UUID, []domain.BIOSSetting{{Name: "BootMode", Value: "Uefi"}}); err != nil {
		t.Fatalf("SaveBIOSSettings: %v", err)
	}
	if err := st.SaveFirmwareComponents(ctx, node.UUID, []domain.FirmwareComponent{{Component: "bios", CurrentVersion: "2.18.0"}}); err != nil {
		t.Fatalf("SaveFirmwareComponents: %v", err)
	}

	// Close and reopen to verify durable WAL persistence
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("re-Open(%s): %v", dbPath, err)
	}
	defer st2.Close()

	got, err := st2.GetNode(ctx, "dell-r650-01")
	if err != nil {
		t.Fatalf("GetNode after reopen: %v", err)
	}
	if got.UUID != node.UUID || got.Health != domain.HealthOK {
		t.Fatalf("unexpected persisted node: %+v", got)
	}
	listed, err := st2.ListNodes(ctx, store.NodeFilter{ProvisionState: domain.StateManageable})
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListNodes got %d, err=%v", len(listed), err)
	}
	ports, err := st2.ListPorts(ctx, node.UUID)
	if err != nil || len(ports) != 1 || ports[0].Address != "aa:bb:cc:dd:ee:01" {
		t.Fatalf("ListPorts after reopen: %+v, err=%v", ports, err)
	}
	bios, err := st2.GetBIOSSettings(ctx, node.UUID)
	if err != nil || len(bios) != 1 || bios[0].Name != "BootMode" {
		t.Fatalf("GetBIOSSettings after reopen: %+v, err=%v", bios, err)
	}

	// Deleting node cascades to ports and sub-resources
	if err := st2.DeleteNode(ctx, node.UUID); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}
	if _, err := st2.GetPort(ctx, port.UUID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected cascaded port deletion (ErrNotFound), got %v", err)
	}
}
