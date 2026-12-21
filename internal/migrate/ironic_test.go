package migrate_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/sarcastic-metal/sarcastic/internal/api/ironic"
	"github.com/sarcastic-metal/sarcastic/internal/bmc/mock"
	"github.com/sarcastic-metal/sarcastic/internal/domain"
	"github.com/sarcastic-metal/sarcastic/internal/engine"
	"github.com/sarcastic-metal/sarcastic/internal/migrate"
	"github.com/sarcastic-metal/sarcastic/internal/store/memory"
	"github.com/sarcastic-metal/sarcastic/internal/store/sqlite"
	"github.com/sarcastic-metal/sarcastic/internal/telemetry"
)

type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func TestImportFromIronicAndCopyStore(t *testing.T) {
	ctx := context.Background()

	// Build a simulated live OpenStack Ironic server with an active Dell PowerEdge host
	srcStore := memory.New()
	instUUID := "deadbeef-dead-4bee-8fff-000000000001"
	node := &domain.Node{
		UUID:           "11111111-2222-4333-8444-555555555555",
		Name:           "prod-dell-r650-01",
		Driver:         "idrac-redfish",
		DriverInfo:     map[string]any{"redfish_address": "idrac-redfish://10.10.0.50"},
		InstanceUUID:   &instUUID,
		InstanceInfo:   map[string]any{"image_source": "https://images.local/ubuntu.raw"},
		ProvisionState: domain.StateActive,
		PowerState:     domain.PowerOn,
		Health:         domain.HealthOK,
		CreatedAt:      time.Now().UTC(),
	}
	_ = srcStore.CreateNode(ctx, node)
	_ = srcStore.CreatePort(ctx, &domain.Port{
		UUID:      "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		NodeUUID:  node.UUID,
		Address:   "aa:bb:cc:dd:ee:50",
		CreatedAt: time.Now().UTC(),
	})
	_ = srcStore.SaveInventory(ctx, node.UUID, &domain.Inventory{
		Inventory:  map[string]any{"cpu": map[string]any{"count": 64}},
		PluginData: map[string]any{},
	})
	_ = srcStore.SaveBIOSSettings(ctx, node.UUID, []domain.BIOSSetting{{Name: "BootMode", Value: "Uefi"}})
	_ = srcStore.SaveFirmwareComponents(ctx, node.UUID, []domain.FirmwareComponent{{Component: "bios", CurrentVersion: "2.18.0"}})

	srcEng := engine.New(srcStore, mock.New(), telemetry.NewMetrics(), nil)
	ironicSrv := ironic.NewServer(srcStore, srcEng, ironic.Config{
		BasicAuthUser: "admin",
		BasicAuthPass: "secret",
	})

	// 1. Import from Ironic HTTP API into a fresh SQLite sarcastic store
	sqlitePath := filepath.Join(t.TempDir(), "imported.db")
	dstSQLite, err := sqlite.Open(sqlitePath)
	if err != nil {
		t.Fatal(err)
	}
	defer dstSQLite.Close()

	report, err := migrate.ImportFromIronic(ctx, migrate.IronicImportConfig{
		Endpoint:  "http://ironic.local/v1",
		Username:  "admin",
		Password:  "secret",
		Transport: handlerTransport{h: ironicSrv},
	}, dstSQLite)
	if err != nil {
		t.Fatalf("ImportFromIronic: %v", err)
	}
	if report.NodesImported != 1 || report.PortsImported != 1 || report.Inventories != 1 || report.BIOSSets != 1 || report.FirmwareSets != 1 {
		t.Fatalf("unexpected import report: %+v", report)
	}

	got, err := dstSQLite.GetNode(ctx, node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProvisionState != domain.StateActive || got.PowerState != domain.PowerOn || *got.InstanceUUID != instUUID {
		t.Fatalf("active host state not preserved: %+v", got)
	}

	// 2. Test Store-to-Store migration (e.g. v1 SQLite -> v2 Postgres HA)
	dstTarget := memory.New()
	copyReport, err := migrate.CopyStore(ctx, dstSQLite, dstTarget)
	if err != nil {
		t.Fatalf("CopyStore: %v", err)
	}
	if copyReport.NodesImported != 1 || copyReport.PortsImported != 1 || copyReport.Inventories != 1 {
		t.Fatalf("unexpected copy report: %+v", copyReport)
	}
}
