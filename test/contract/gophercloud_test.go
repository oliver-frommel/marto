package contract_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/httpbasic"
	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/conductors"
	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/drivers"
	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/nodes"
	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/ports"
	"github.com/gophercloud/gophercloud/v2/openstack/utils"

	"github.com/oliver-frommel/marto/internal/agent/ipa"
	"github.com/oliver-frommel/marto/internal/api/ironic"
	"github.com/oliver-frommel/marto/internal/bmc/mock"
	"github.com/oliver-frommel/marto/internal/bmc/redfish"
	"github.com/oliver-frommel/marto/internal/engine"
	"github.com/oliver-frommel/marto/internal/idracsim"
	"github.com/oliver-frommel/marto/internal/store/sqlite"
	"github.com/oliver-frommel/marto/internal/telemetry"
)

// inMemoryTransport routes real Gophercloud v2 HTTP requests directly to
// marto's http.Handler without opening a loopback TCP socket.
type inMemoryTransport struct {
	handler http.Handler
}

func (t inMemoryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.handler.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func newGophercloudClient(t *testing.T) (*gophercloud.ServiceClient, *engine.Engine, func()) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "contract.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	metrics := telemetry.NewMetrics()
	eng := engine.New(st, mock.New(), metrics, nil)
	srv := ironic.NewServer(st, eng, ironic.Config{Metrics: metrics})

	provider := &gophercloud.ProviderClient{
		HTTPClient: http.Client{Transport: inMemoryTransport{handler: srv}},
	}
	client := &gophercloud.ServiceClient{
		ProviderClient: provider,
		Endpoint:       "http://marto.local/v1/",
		Type:           "baremetal",
	}
	// Negotiate BMO's baseline microversion (1.89)
	client.Microversion = "1.89"

	cleanup := func() {
		eng.Wait()
		_ = st.Close()
	}
	return client, eng, cleanup
}

func TestGophercloudV2BaremetalContract(t *testing.T) {
	ctx := context.Background()
	client, eng, cleanup := newGophercloudClient(t)
	defer cleanup()

	// 1. Create a Dell iDRAC node via Gophercloud v2
	created, err := nodes.Create(ctx, client, nodes.CreateOpts{
		Name:   "idrac-node-01",
		Driver: "idrac-redfish",
		DriverInfo: map[string]any{
			"redfish_address":  "https://10.0.0.50",
			"redfish_username": "root",
			"redfish_password": "calvin",
		},
	}).Extract()
	if err != nil {
		t.Fatalf("gophercloud nodes.Create: %v", err)
	}
	if created.UUID == "" || created.ProvisionState != "enroll" {
		t.Fatalf("unexpected created node: %+v", created)
	}

	// 2. Patch node via Gophercloud UpdateOpts (RFC 6902 JSON Patch)
	updated, err := nodes.Update(ctx, client, created.UUID, nodes.UpdateOpts{
		nodes.UpdateOperation{
			Op:    nodes.AddOp,
			Path:  "/instance_info/image_source",
			Value: "https://images.local/coreos.raw",
		},
	}).Extract()
	if err != nil {
		t.Fatalf("gophercloud nodes.Update: %v", err)
	}
	if updated.InstanceInfo["image_source"] != "https://images.local/coreos.raw" {
		t.Fatalf("instance_info not updated: %+v", updated.InstanceInfo)
	}

	// 3. Validate node via Gophercloud
	validation, err := nodes.Validate(ctx, client, created.UUID).Extract()
	if err != nil {
		t.Fatalf("gophercloud nodes.Validate: %v", err)
	}
	if !validation.Power.Result || !validation.Management.Result {
		t.Fatalf("expected valid power & management, got %+v", validation)
	}

	// 4. Create & query Ports by MAC address via Gophercloud (BMO bootMACAddress check)
	port, err := ports.Create(ctx, client, ports.CreateOpts{
		NodeUUID: created.UUID,
		Address:  "00:11:22:33:44:55",
	}).Extract()
	if err != nil {
		t.Fatalf("gophercloud ports.Create: %v", err)
	}
	if port.UUID == "" || port.Address != "00:11:22:33:44:55" {
		t.Fatalf("unexpected port: %+v", port)
	}
	allPages, err := ports.List(client, ports.ListOpts{Address: "00:11:22:33:44:55"}).AllPages(ctx)
	if err != nil {
		t.Fatalf("gophercloud ports.List(address): %v", err)
	}
	matchedPorts, err := ports.ExtractPorts(allPages)
	if err != nil || len(matchedPorts) != 1 || matchedPorts[0].UUID != port.UUID {
		t.Fatalf("expected 1 port matching MAC, got %+v err=%v", matchedPorts, err)
	}

	// 4b. Management boot_device & supported boot devices via Gophercloud v2
	supported, err := nodes.GetSupportedBootDevices(ctx, client, created.UUID).Extract()
	if err != nil || len(supported) == 0 {
		t.Fatalf("gophercloud nodes.GetSupportedBootDevices: %v %v", supported, err)
	}
	if err := nodes.SetBootDevice(ctx, client, created.UUID, nodes.BootDeviceOpts{
		BootDevice: "cdrom",
		Persistent: false,
	}).ExtractErr(); err != nil {
		t.Fatalf("gophercloud nodes.SetBootDevice: %v", err)
	}
	bd, err := nodes.GetBootDevice(ctx, client, created.UUID).Extract()
	if err != nil || bd.BootDevice != "cdrom" {
		t.Fatalf("gophercloud nodes.GetBootDevice: %+v err=%v", bd, err)
	}

	// 5. Drive Provision State: enroll -> manageable -> available -> active -> deleted
	for _, target := range []nodes.TargetProvisionState{
		nodes.TargetManage,
		nodes.TargetProvide,
		nodes.TargetActive,
	} {
		if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{
			Target: target,
		}).ExtractErr(); err != nil {
			t.Fatalf("ChangeProvisionState(%s): %v", target, err)
		}
		eng.Wait()
	}

	active, err := nodes.Get(ctx, client, created.UUID).Extract()
	if err != nil {
		t.Fatalf("nodes.Get: %v", err)
	}
	if active.ProvisionState != "active" || active.PowerState != "power on" {
		t.Fatalf("expected active + power on, got state=%q power=%q", active.ProvisionState, active.PowerState)
	}

	// 6. Read BIOS & Firmware components via Gophercloud
	biosList, err := nodes.ListBIOSSettings(ctx, client, created.UUID, nil).Extract()
	if err != nil || len(biosList) == 0 {
		t.Fatalf("ListBIOSSettings: len=%d err=%v", len(biosList), err)
	}
	fwList, err := nodes.ListFirmware(ctx, client, created.UUID).Extract()
	if err != nil || len(fwList) == 0 {
		t.Fatalf("ListFirmware: len=%d err=%v", len(fwList), err)
	}

	// 7. Deprovision & delete via Gophercloud
	if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{
		Target: nodes.TargetDeleted,
	}).ExtractErr(); err != nil {
		t.Fatalf("ChangeProvisionState(deleted): %v", err)
	}
	eng.Wait()

	if err := nodes.Delete(ctx, client, created.UUID).ExtractErr(); err != nil {
		t.Fatalf("nodes.Delete: %v", err)
	}
}

// TestGophercloudV2BMOStartupWithBasicAuth exercises the exact BMO v0.14.1 client
// startup flow: httpbasic.NewBareMetalHTTPBasic + utils.GetSupportedMicroversions
// (which calls GET /v1/ via ProviderClient without Basic Auth headers), plus
// /v1/drivers, /v1/conductors, and JSON Patch key removal.
func TestGophercloudV2BMOStartupWithBasicAuth(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "bmo-auth.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer st.Close()

	metrics := telemetry.NewMetrics()
	eng := engine.New(st, mock.New(), metrics, nil)
	defer eng.Wait()

	srv := ironic.NewServer(st, eng, ironic.Config{
		BasicAuthUser: "ironic",
		BasicAuthPass: "ironic",
		Metrics:       metrics,
	})

	client, err := httpbasic.NewBareMetalHTTPBasic(httpbasic.EndpointOpts{
		IronicEndpoint:     "http://[fd00:b0b::10:1]:6385/v1/",
		IronicUser:         "ironic",
		IronicUserPassword: "ironic",
	})
	if err != nil {
		t.Fatalf("httpbasic.NewBareMetalHTTPBasic: %v", err)
	}
	client.HTTPClient = http.Client{Transport: inMemoryTransport{handler: srv}}

	// Exact call made by BMO clients.GetAvailableFeatures()
	mvs, err := utils.GetSupportedMicroversions(ctx, client)
	if err != nil {
		t.Fatalf("utils.GetSupportedMicroversions failed: %v", err)
	}
	if mvs.MaxMajor != 1 || mvs.MaxMinor < 110 {
		t.Fatalf("expected max microversion >= 1.110, got %d.%d", mvs.MaxMajor, mvs.MaxMinor)
	}
	client.Microversion = "1.110"

	// Drivers & Conductors discovery
	drvPages, err := drivers.ListDrivers(client, drivers.ListDriversOpts{Detail: true}).AllPages(ctx)
	if err != nil {
		t.Fatalf("drivers.ListDrivers: %v", err)
	}
	drvList, err := drivers.ExtractDrivers(drvPages)
	if err != nil || len(drvList) == 0 {
		t.Fatalf("drivers.ExtractDrivers: len=%d err=%v", len(drvList), err)
	}
	redfishDrv, err := drivers.GetDriverDetails(ctx, client, "redfish").Extract()
	if err != nil || redfishDrv.Name != "redfish" || redfishDrv.DefaultBootInterface != "redfish-virtual-media" {
		t.Fatalf("drivers.GetDriverDetails(redfish): %+v err=%v", redfishDrv, err)
	}

	condPages, err := conductors.List(client, conductors.ListOpts{Detail: true}).AllPages(ctx)
	if err != nil {
		t.Fatalf("conductors.List: %v", err)
	}
	condList, err := conductors.ExtractConductors(condPages)
	if err != nil || len(condList) != 1 || !condList[0].Alive {
		t.Fatalf("conductors.ExtractConductors: %+v err=%v", condList, err)
	}

	// Verify JSON Patch RemoveOp actually deletes map keys on a node
	created, err := nodes.Create(ctx, client, nodes.CreateOpts{
		Name:   "baremetal-operator-system~bmc1",
		Driver: "redfish",
		DriverInfo: map[string]any{
			"redfish_address":   "https://[fd00:b0b::20:1]",
			"redfish_system_id": "/redfish/v1/Systems/1",
			"redfish_username":  "admin",
			"redfish_password":  "password",
			"redfish_verify_ca": false,
		},
	}).Extract()
	if err != nil {
		t.Fatalf("nodes.Create: %v", err)
	}
	if _, err := nodes.Update(ctx, client, created.UUID, nodes.UpdateOpts{
		nodes.UpdateOperation{Op: nodes.AddOp, Path: "/instance_info/boot_iso", Value: "https://example.com/talos.iso"},
		nodes.UpdateOperation{Op: nodes.AddOp, Path: "/instance_info/image_source", Value: "https://example.com/old.img"},
	}).Extract(); err != nil {
		t.Fatalf("nodes.Update(add): %v", err)
	}
	patched, err := nodes.Update(ctx, client, created.UUID, nodes.UpdateOpts{
		nodes.UpdateOperation{Op: nodes.RemoveOp, Path: "/instance_info/image_source"},
	}).Extract()
	if err != nil {
		t.Fatalf("nodes.Update(remove): %v", err)
	}
	if _, stillPresent := patched.InstanceInfo["image_source"]; stillPresent {
		t.Fatalf("expected image_source to be removed, still present: %+v", patched.InstanceInfo)
	}
	if patched.InstanceInfo["boot_iso"] != "https://example.com/talos.iso" {
		t.Fatalf("expected boot_iso preserved, got %+v", patched.InstanceInfo)
	}
}

// TestGophercloudV2OutOfBandRedfishInspection exercises the exact BMO v0.14.1
// `inspectionMode: fast` workflow against the Redfish driver + Dell iDRAC simulator
// even when an in-band IPA agent client is configured on the engine.
func TestGophercloudV2OutOfBandRedfishInspection(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "oob-inspect.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer st.Close()

	sim := idracsim.New(idracsim.Faults{})
	rfDrv := redfish.New(redfish.WithTransport(inMemoryTransport{handler: sim}))
	metrics := telemetry.NewMetrics()
	eng := engine.New(st, rfDrv, metrics, nil)
	// Attach an IPA client (just like cmd/marto does) to verify inspect_interface=idrac-redfish
	// takes the out-of-band Redfish path instead of trying to boot an IPA ramdisk.
	eng.SetAgentClient(ipa.NewClient(), engine.AgentConfig{APIURL: "http://marto.local:6385"})
	defer eng.Wait()

	srv := ironic.NewServer(st, eng, ironic.Config{
		BasicAuthUser: "ironic",
		BasicAuthPass: "ironic",
		Metrics:       metrics,
	})

	client, err := httpbasic.NewBareMetalHTTPBasic(httpbasic.EndpointOpts{
		IronicEndpoint:     "http://marto.local:6385/v1/",
		IronicUser:         "ironic",
		IronicUserPassword: "ironic",
	})
	if err != nil {
		t.Fatalf("httpbasic: %v", err)
	}
	client.HTTPClient = http.Client{Transport: inMemoryTransport{handler: srv}}
	client.Microversion = "1.110"

	// 1. Create node and move enroll -> manageable
	created, err := nodes.Create(ctx, client, nodes.CreateOpts{
		Name:   "baremetal-operator-system~dell-fast",
		Driver: "idrac",
		DriverInfo: map[string]any{
			"redfish_address":   "https://10.0.0.50",
			"redfish_system_id": "/redfish/v1/Systems/System.Embedded.1",
			"redfish_username":  "root",
			"redfish_password":  "calvin",
			"redfish_verify_ca": false,
		},
	}).Extract()
	if err != nil {
		t.Fatalf("nodes.Create: %v", err)
	}
	if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{
		Target: nodes.TargetManage,
	}).ExtractErr(); err != nil {
		t.Fatalf("manage: %v", err)
	}
	eng.Wait()

	// 2. BMO checks GET /v1/nodes/{id}/inventory -> expects 404 on fresh node
	if _, err := nodes.GetInventory(ctx, client, created.UUID).Extract(); !gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
		t.Fatalf("expected 404 before inspection, got err=%v", err)
	}

	// 3. BMO patches inspect_interface=idrac-redfish and triggers TargetInspect
	if _, err := nodes.Update(ctx, client, created.UUID, nodes.UpdateOpts{
		nodes.UpdateOperation{Op: nodes.AddOp, Path: "/inspect_interface", Value: "idrac-redfish"},
	}).Extract(); err != nil {
		t.Fatalf("nodes.Update(inspect_interface): %v", err)
	}
	if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{
		Target: nodes.TargetInspect,
	}).ExtractErr(); err != nil {
		t.Fatalf("inspect: %v", err)
	}
	eng.Wait()

	// 4. Node must return directly to manageable (no inspect wait / no ramdisk boot!)
	inspected, err := nodes.Get(ctx, client, created.UUID).Extract()
	if err != nil {
		t.Fatalf("nodes.Get: %v", err)
	}
	if inspected.ProvisionState != "manageable" {
		t.Fatalf("expected manageable after OOB inspection, got %q (last_error=%q)", inspected.ProvisionState, inspected.LastError)
	}
	if inspected.InspectionFinishedAt == nil {
		t.Fatalf("expected inspection_finished_at to be populated")
	}
	if inspected.Properties["cpu_arch"] != "x86_64" || inspected.Properties["cpus"] != float64(64) || inspected.Properties["memory_mb"] != float64(262144) {
		t.Fatalf("unexpected node properties after OOB inspection: %+v", inspected.Properties)
	}
	if sim.Stats().VMediaMounts != 0 {
		t.Fatalf("OOB inspection must not mount virtual media, got %d mounts", sim.Stats().VMediaMounts)
	}

	// 5. BMO calls GET /v1/nodes/{id}/inventory and extracts HardwareDetails via Gophercloud
	invData, err := nodes.GetInventory(ctx, client, created.UUID).Extract()
	if err != nil {
		t.Fatalf("nodes.GetInventory: %v", err)
	}
	if invData.Inventory.CPU.Count != 64 || invData.Inventory.CPU.Architecture != "x86_64" || invData.Inventory.CPU.Frequency != "3200" {
		t.Fatalf("unexpected extracted CPU: %+v", invData.Inventory.CPU)
	}
	if invData.Inventory.Memory.PhysicalMb != 262144 {
		t.Fatalf("unexpected extracted memory: %+v", invData.Inventory.Memory)
	}
	if len(invData.Inventory.Interfaces) != 2 || len(invData.Inventory.Disks) != 2 {
		t.Fatalf("expected 2 NICs and 2 disks, got nics=%d disks=%d", len(invData.Inventory.Interfaces), len(invData.Inventory.Disks))
	}
	if invData.Inventory.SystemVendor.Manufacturer != "Dell Inc." || invData.Inventory.SystemVendor.Firmware.Version != "2.18.0" {
		t.Fatalf("unexpected system_vendor: %+v", invData.Inventory.SystemVendor)
	}
	stdPlugin, err := invData.PluginData.AsStandardData()
	if err != nil || len(stdPlugin.MACs) != 2 || len(stdPlugin.AllInterfaces) != 2 {
		t.Fatalf("PluginData.AsStandardData failed: %+v err=%v", stdPlugin, err)
	}

	// 6. Verify Ports were automatically registered for discovered NIC MACs
	portPages, err := ports.List(client, ports.ListOpts{NodeUUID: created.UUID}).AllPages(ctx)
	if err != nil {
		t.Fatalf("ports.List: %v", err)
	}
	portList, err := ports.ExtractPorts(portPages)
	if err != nil || len(portList) != 2 {
		t.Fatalf("expected 2 auto-discovered ports, got %+v err=%v", portList, err)
	}
}
