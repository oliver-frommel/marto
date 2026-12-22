package redfish_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/bmc/redfish"
	"github.com/oliver-frommel/marto/internal/idracsim"
)

type handlerTransport struct {
	h http.Handler
}

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func TestInspectHardwareDellIDRAC(t *testing.T) {
	sim := idracsim.New(idracsim.Faults{})
	drv := redfish.New(redfish.WithTransport(handlerTransport{h: sim}))
	ep := bmc.Endpoint{
		Address:  "https://10.0.0.50",
		Username: "root",
		Password: "calvin",
	}

	inv, err := drv.InspectHardware(context.Background(), ep)
	if err != nil {
		t.Fatalf("InspectHardware: %v", err)
	}

	cpu, _ := inv.Inventory["cpu"].(map[string]any)
	if cpu["count"] != 64 || cpu["architecture"] != "x86_64" || cpu["frequency"] != "3200" {
		t.Fatalf("unexpected cpu inventory: %+v", cpu)
	}
	mem, _ := inv.Inventory["memory"].(map[string]any)
	if mem["physical_mb"] != 262144 {
		t.Fatalf("expected 262144 MiB (absent DIMM skipped), got %+v", mem)
	}
	ifaces, _ := inv.Inventory["interfaces"].([]any)
	if len(ifaces) != 2 {
		t.Fatalf("expected 2 interfaces, got %d: %+v", len(ifaces), ifaces)
	}
	firstNIC, _ := ifaces[0].(map[string]any)
	if firstNIC["mac_address"] != "b0:7b:25:11:22:33" || firstNIC["has_carrier"] != true {
		t.Fatalf("unexpected first NIC: %+v", firstNIC)
	}
	disks, _ := inv.Inventory["disks"].([]any)
	if len(disks) != 2 {
		t.Fatalf("expected 2 drives, got %d: %+v", len(disks), disks)
	}
	ssd, _ := disks[0].(map[string]any)
	hdd, _ := disks[1].(map[string]any)
	if ssd["rotational"] != false || ssd["wwn"] != "5002538F01A2B3C4" {
		t.Fatalf("unexpected SSD entry: %+v", ssd)
	}
	if hdd["rotational"] != true || hdd["vendor"] != "SEAGATE" {
		t.Fatalf("unexpected HDD entry: %+v", hdd)
	}
	sv, _ := inv.Inventory["system_vendor"].(map[string]any)
	if sv["manufacturer"] != "Dell Inc." || sv["product_name"] != "PowerEdge R650" || sv["serial_number"] != "SVCTAG1" {
		t.Fatalf("unexpected system_vendor: %+v", sv)
	}
	macs, _ := inv.PluginData["macs"].([]string)
	if len(macs) != 2 {
		t.Fatalf("expected 2 plugin_data macs, got %+v", macs)
	}
}

// TestInspectHardwareMinimalBMC verifies graceful fallback on minimal Redfish BMCs
// (e.g., qemu-bmc) where Processors/Memory/EthernetInterfaces/Storage return 404 and
// only System summaries + SimpleStorage are available.
func TestInspectHardwareMinimalBMC(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /redfish/v1/Systems/1", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"@odata.id":    "/redfish/v1/Systems/1",
			"Id":           "1",
			"Manufacturer": "QEMU",
			"Model":        "Standard PC (i440FX + PIIX, 1996)",
			"Boot": map[string]string{
				"BootSourceOverrideMode": "Legacy",
			},
			"ProcessorSummary": map[string]any{
				"Count":        2,
				"Model":        "QEMU Virtual CPU",
				"Architecture": "x86-64",
			},
			"MemorySummary": map[string]any{
				"TotalSystemMemoryGiB": 2.0,
			},
		})
	})
	mux.HandleFunc("GET /redfish/v1/Systems/1/SimpleStorage", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Members": []map[string]string{{"@odata.id": "/redfish/v1/Systems/1/SimpleStorage/1"}},
		})
	})
	mux.HandleFunc("GET /redfish/v1/Systems/1/SimpleStorage/1", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": "1",
			"Devices": []map[string]any{
				{
					"Name":          "virtio-disk0",
					"Manufacturer":  "QEMU",
					"Model":         "QEMU HARDDISK",
					"CapacityBytes": int64(21474836480),
					"Status":        map[string]string{"State": "Enabled"},
				},
			},
		})
	})

	drv := redfish.New(redfish.WithTransport(handlerTransport{h: mux}))
	ep := bmc.Endpoint{
		Address:  "https://[fd00:b0b::20:1]",
		SystemID: "/redfish/v1/Systems/1",
		Username: "admin",
		Password: "password",
	}

	inv, err := drv.InspectHardware(context.Background(), ep)
	if err != nil {
		t.Fatalf("InspectHardware on minimal BMC: %v", err)
	}
	cpu, _ := inv.Inventory["cpu"].(map[string]any)
	if cpu["count"] != 2 || cpu["architecture"] != "x86_64" {
		t.Fatalf("unexpected fallback cpu: %+v", cpu)
	}
	mem, _ := inv.Inventory["memory"].(map[string]any)
	if mem["physical_mb"] != 2048 {
		t.Fatalf("expected 2048 MiB from MemorySummary, got %+v", mem)
	}
	boot, _ := inv.Inventory["boot"].(map[string]any)
	if boot["current_boot_mode"] != "bios" {
		t.Fatalf("expected boot mode bios, got %+v", boot)
	}
	disks, _ := inv.Inventory["disks"].([]any)
	if len(disks) != 1 {
		t.Fatalf("expected 1 SimpleStorage disk, got %+v", disks)
	}
	if inv.Inventory["bmc_address"] != "fd00:b0b::20:1" {
		t.Fatalf("expected bmc_address=fd00:b0b::20:1, got %v", inv.Inventory["bmc_address"])
	}
}
