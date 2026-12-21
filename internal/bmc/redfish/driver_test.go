package redfish_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/bmc/redfish"
	"github.com/oliver-frommel/marto/internal/domain"
)

// fakeIDRAC simulates a Dell PowerEdge iDRAC9 Redfish API in-memory,
// including session tokens, lying-BMC fault injection, and Manager.Reset.
type fakeIDRAC struct {
	mu           sync.Mutex
	powerState   string
	healthRollup string
	bootTarget   string
	bootEnabled  string
	bootMode     string
	cdImage      string
	cdInserted   bool
	usbImage     string
	usbInserted  bool
	bios         map[string]any
	pendingBIOS  map[string]any
	jobs         map[string]map[string]any
	volumes      []string

	// Session & fault-injection controls
	supportSessions      bool
	sessionToken         string
	sessionCreates       int
	sessionDeletes       int
	lcBusyCount          int
	expireTokenOnce      bool
	ignoreInsertCount    int
	ignoreBootPatchCount int
	ignoreGracefulOff    bool
	bmcResetCount        int
}

func newFakeIDRAC() *fakeIDRAC {
	return &fakeIDRAC{
		powerState:      "Off",
		healthRollup:    "OK",
		bootTarget:      "Hdd",
		bootEnabled:     "Once",
		bootMode:        "UEFI",
		supportSessions: true,
		bios: map[string]any{
			"BootMode":           "Uefi",
			"ProcVirtualization": "Enabled",
		},
		jobs: map[string]map[string]any{},
	}
}

func (f *fakeIDRAC) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	f.serve(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func (f *fakeIDRAC) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	writeJSON := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/redfish/v1/SessionService/Sessions":
		if !f.supportSessions {
			w.WriteHeader(404)
			return
		}
		f.sessionCreates++
		f.sessionToken = "idrac-tok-" + string(rune('0'+f.sessionCreates))
		w.Header().Set("X-Auth-Token", f.sessionToken)
		w.Header().Set("Location", "/redfish/v1/SessionService/Sessions/1")
		w.WriteHeader(201)
		return

	case f.supportSessions && f.expireTokenOnce && r.Header.Get("X-Auth-Token") != "":
		f.expireTokenOnce = false
		w.WriteHeader(401)
		return

	case r.Method == http.MethodPost && r.URL.Path == "/redfish/v1/Managers/iDRAC.Embedded.1/Actions/Manager.Reset":
		f.bmcResetCount++
		f.ignoreInsertCount = 0 // BMC reset unwedges stuck virtual media
		w.WriteHeader(204)
		return

	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/redfish/v1/SessionService/Sessions/"):
		f.sessionDeletes++
		w.WriteHeader(204)
		return

	case r.Method == http.MethodPost && r.URL.Path == "/redfish/v1/Managers/iDRAC.Embedded.1/Oem/Dell/DellLCService/Actions/DellLCService.GetRemoteServicesAPIStatus":
		if f.lcBusyCount > 0 {
			f.lcBusyCount--
			writeJSON(200, map[string]string{"LCStatus": "Busy", "Status": "NotReady"})
			return
		}
		writeJSON(200, map[string]string{"LCStatus": "Ready", "Status": "Ready"})
		return

	case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/Systems":
		writeJSON(200, map[string]any{"Members": []map[string]string{{"@odata.id": "/redfish/v1/Systems/System.Embedded.1"}}})

	case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/Systems/System.Embedded.1":
		w.Header().Set("ETag", `"etag-v1"`)
		writeJSON(200, map[string]any{
			"@odata.id":    "/redfish/v1/Systems/System.Embedded.1",
			"Id":           "System.Embedded.1",
			"Manufacturer": "Dell Inc.",
			"Model":        "PowerEdge R650",
			"PowerState":   f.powerState,
			"Status":       map[string]string{"Health": "OK", "HealthRollup": f.healthRollup},
			"Boot": map[string]string{
				"BootSourceOverrideTarget":  f.bootTarget,
				"BootSourceOverrideEnabled": f.bootEnabled,
				"BootSourceOverrideMode":    f.bootMode,
			},
			"Bios":    map[string]string{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Bios"},
			"Storage": map[string]string{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Storage"},
			"Links":   map[string]any{"ManagedBy": []map[string]string{{"@odata.id": "/redfish/v1/Managers/iDRAC.Embedded.1"}}},
		})

	case r.Method == http.MethodPatch && r.URL.Path == "/redfish/v1/Systems/System.Embedded.1":
		if f.ignoreBootPatchCount > 0 {
			f.ignoreBootPatchCount--
			w.WriteHeader(204) // Lying BMC: says 204 without applying!
			return
		}
		var body struct {
			Boot map[string]string `json:"Boot"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if v := body.Boot["BootSourceOverrideTarget"]; v != "" {
			f.bootTarget = v
		}
		if v := body.Boot["BootSourceOverrideEnabled"]; v != "" {
			f.bootEnabled = v
		}
		if v := body.Boot["BootSourceOverrideMode"]; v != "" {
			f.bootMode = v
		}
		w.WriteHeader(204)

	case r.Method == http.MethodPost && r.URL.Path == "/redfish/v1/Systems/System.Embedded.1/Actions/ComputerSystem.Reset":
		var body struct {
			ResetType string `json:"ResetType"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body.ResetType {
		case "On", "ForceRestart", "GracefulRestart":
			f.powerState = "On"
		case "GracefulShutdown":
			if !f.ignoreGracefulOff {
				f.powerState = "Off"
			}
		case "ForceOff":
			f.powerState = "Off"
		}
		w.WriteHeader(204)

	case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/Managers/iDRAC.Embedded.1/VirtualMedia":
		writeJSON(200, map[string]any{
			"Members": []map[string]string{
				{"@odata.id": "/redfish/v1/Managers/iDRAC.Embedded.1/VirtualMedia/CD"},
				{"@odata.id": "/redfish/v1/Managers/iDRAC.Embedded.1/VirtualMedia/RemovableDisk"},
			},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/Managers/iDRAC.Embedded.1/VirtualMedia/CD":
		writeJSON(200, map[string]any{
			"@odata.id":  r.URL.Path,
			"Id":         "CD",
			"MediaTypes": []string{"CD", "DVD"},
			"Image":      f.cdImage,
			"Inserted":   f.cdInserted,
		})

	case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/Managers/iDRAC.Embedded.1/VirtualMedia/RemovableDisk":
		writeJSON(200, map[string]any{
			"@odata.id":  r.URL.Path,
			"Id":         "RemovableDisk",
			"MediaTypes": []string{"USBStick"},
			"Image":      f.usbImage,
			"Inserted":   f.usbInserted,
		})

	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/VirtualMedia.InsertMedia"):
		if f.ignoreInsertCount > 0 {
			f.ignoreInsertCount--
			w.WriteHeader(204) // Lying BMC: says 204 while leaving Inserted=false!
			return
		}
		var body struct {
			Image    string `json:"Image"`
			Inserted bool   `json:"Inserted"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.Contains(r.URL.Path, "/CD/") {
			if f.cdInserted {
				w.WriteHeader(409) // Enforce Dell iDRAC eject-before-insert rule
				return
			}
			f.cdImage = body.Image
			f.cdInserted = true
		} else {
			f.usbImage = body.Image
			f.usbInserted = true
		}
		w.WriteHeader(204)

	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/VirtualMedia.EjectMedia"):
		if strings.Contains(r.URL.Path, "/CD/") {
			f.cdImage = ""
			f.cdInserted = false
		} else {
			f.usbImage = ""
			f.usbInserted = false
		}
		w.WriteHeader(204)

	case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/Systems/System.Embedded.1/Bios":
		writeJSON(200, map[string]any{
			"@odata.id":         r.URL.Path,
			"AttributeRegistry": "BiosAttributeRegistry.v1_0_0",
			"Attributes":        f.bios,
			"@Redfish.Settings": map[string]any{
				"SettingsObject": map[string]string{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Bios/Settings"},
			},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/Registries/BiosAttributeRegistry.v1_0_0":
		writeJSON(200, map[string]any{
			"Location": []map[string]string{
				{"Language": "en", "Uri": "/redfish/v1/Registries/BiosAttributeRegistry.v1_0_0.json"},
			},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/Registries/BiosAttributeRegistry.v1_0_0.json":
		writeJSON(200, map[string]any{
			"RegistryEntries": map[string]any{
				"Attributes": []map[string]any{
					{
						"AttributeName": "BootMode",
						"Type":          "Enumeration",
						"ReadOnly":      false,
						"ResetRequired": true,
						"Value":         []map[string]string{{"ValueName": "Bios"}, {"ValueName": "Uefi"}},
					},
					{
						"AttributeName": "ProcVirtualization",
						"Type":          "Enumeration",
						"ReadOnly":      false,
						"ResetRequired": true,
						"Value":         []map[string]string{{"ValueName": "Enabled"}, {"ValueName": "Disabled"}},
					},
				},
			},
		})

	case r.Method == http.MethodPatch && r.URL.Path == "/redfish/v1/Systems/System.Embedded.1/Bios/Settings":
		var body struct {
			Attributes map[string]any `json:"Attributes"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.pendingBIOS = body.Attributes
		w.WriteHeader(200)

	case r.Method == http.MethodPost && r.URL.Path == "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs":
		jobURI := "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs/JID_1001"
		f.jobs[jobURI] = map[string]any{
			"Id":              "JID_1001",
			"JobState":        "Completed",
			"PercentComplete": 100,
			"Message":         "Successfully applied Dell LC job",
		}
		w.Header().Set("Location", jobURI)
		w.WriteHeader(202)

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs/"):
		if job, ok := f.jobs[r.URL.Path]; ok {
			writeJSON(200, job)
			return
		}
		w.WriteHeader(404)

	case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/UpdateService/FirmwareInventory":
		writeJSON(200, map[string]any{
			"Members": []map[string]string{
				{"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory/Installed-159-2.18.0"},
				{"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory/Previous-159-2.17.0"},
				{"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory/Installed-25227-7.10.50.00"},
			},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/UpdateService/FirmwareInventory/Installed-159-2.18.0":
		writeJSON(200, map[string]string{"Id": "BIOS", "Name": "BIOS", "Version": "2.18.0"})

	case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/UpdateService/FirmwareInventory/Installed-25227-7.10.50.00":
		writeJSON(200, map[string]string{"Id": "iDRAC", "Name": "Integrated Dell Remote Access Controller", "Version": "7.10.50.00"})

	case r.Method == http.MethodPost && r.URL.Path == "/redfish/v1/UpdateService/Actions/UpdateService.SimpleUpdate":
		jobURI := "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs/JID_FW_2001"
		f.jobs[jobURI] = map[string]any{"JobState": "Completed", "PercentComplete": 100}
		w.Header().Set("Location", jobURI)
		w.WriteHeader(202)

	case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/Systems/System.Embedded.1/Storage":
		writeJSON(200, map[string]any{
			"Members": []map[string]string{{"@odata.id": "/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1"}},
		})

	case r.Method == http.MethodPost && r.URL.Path == "/redfish/v1/Systems/System.Embedded.1/Storage/RAID.Integrated.1-1/Volumes":
		f.volumes = append(f.volumes, "Disk.Virtual.0:RAID.Integrated.1-1")
		jobURI := "/redfish/v1/Managers/iDRAC.Embedded.1/Jobs/JID_RAID_3001"
		f.jobs[jobURI] = map[string]any{"JobState": "Completed", "PercentComplete": 100}
		w.Header().Set("Location", jobURI)
		w.WriteHeader(202)

	default:
		w.WriteHeader(404)
	}
}

func TestParseEndpointAddress(t *testing.T) {
	base, sys, err := redfish.ParseEndpointAddress("idrac-redfish://10.0.0.10/redfish/v1/Systems/System.Embedded.1", "")
	if err != nil {
		t.Fatal(err)
	}
	if base != "https://10.0.0.10" || sys != "/redfish/v1/Systems/System.Embedded.1" {
		t.Fatalf("got (%q, %q)", base, sys)
	}

	base2, sys2, err := redfish.ParseEndpointAddress("redfish-virtualmedia+http://10.0.0.11:8000/redfish/v1/Systems/1", "")
	if err != nil {
		t.Fatal(err)
	}
	if base2 != "http://10.0.0.11:8000" || sys2 != "/redfish/v1/Systems/1" {
		t.Fatalf("got (%q, %q)", base2, sys2)
	}
}

func TestDellIDRACRedfishDriverEndToEnd(t *testing.T) {
	ctx := context.Background()
	idracBMC := newFakeIDRAC()
	idracBMC.lcBusyCount = 1 // Exercise DellLCService.GetRemoteServicesAPIStatus readiness wait!
	drv := redfish.New(
		redfish.WithTransport(idracBMC),
		redfish.WithVerifyPolicy(3, time.Millisecond),
	)
	ep := bmc.Endpoint{
		Address:    "idrac-redfish://10.0.0.10/redfish/v1/Systems/System.Embedded.1",
		Username:   "root",
		Password:   "calvin",
		VendorHint: "idrac-redfish",
	}

	// Power & Health
	if err := drv.SetPowerState(ctx, ep, "power on"); err != nil {
		t.Fatalf("SetPowerState(on): %v", err)
	}
	ps, err := drv.GetPowerState(ctx, ep)
	if err != nil || ps != domain.PowerOn {
		t.Fatalf("GetPowerState = %q, err=%v", ps, err)
	}
	h, err := drv.GetHealth(ctx, ep)
	if err != nil || h != domain.HealthOK {
		t.Fatalf("GetHealth = %q, err=%v", h, err)
	}

	// Boot Device
	if err := drv.SetBootDevice(ctx, ep, bmc.BootConfig{Device: "cdrom", Mode: "uefi", Persistent: false}); err != nil {
		t.Fatalf("SetBootDevice: %v", err)
	}
	bootCfg, err := drv.GetBootDevice(ctx, ep)
	if err != nil || bootCfg.Device != "cdrom" || bootCfg.Mode != "uefi" || bootCfg.Persistent {
		t.Fatalf("unexpected bootCfg: %+v, err=%v", bootCfg, err)
	}

	// Virtual Media: attach CD, re-attach (auto-ejects first per iDRAC quirk), attach RemovableDisk, list, detach
	if err := drv.AttachVirtualMedia(ctx, ep, "cdrom", "https://media.local/live1.iso"); err != nil {
		t.Fatalf("AttachVirtualMedia(1): %v", err)
	}
	if err := drv.AttachVirtualMedia(ctx, ep, "cdrom", "https://media.local/live2.iso"); err != nil {
		t.Fatalf("AttachVirtualMedia(replace): %v", err)
	}
	if err := drv.AttachVirtualMedia(ctx, ep, "usb", "https://media.local/configdrive.iso"); err != nil {
		t.Fatalf("AttachVirtualMedia(usb): %v", err)
	}
	vms, err := drv.ListVirtualMedia(ctx, ep)
	if err != nil || len(vms) != 2 {
		t.Fatalf("ListVirtualMedia = %+v, err=%v", vms, err)
	}
	if err := drv.DetachVirtualMedia(ctx, ep, ""); err != nil {
		t.Fatalf("DetachVirtualMedia: %v", err)
	}

	// BIOS read (including Dell BiosRegistry schema metadata) + apply + Dell LC Job polling
	bios, err := drv.GetBIOSSettings(ctx, ep)
	if err != nil || len(bios) != 2 {
		t.Fatalf("GetBIOSSettings = %+v, err=%v", bios, err)
	}
	for _, s := range bios {
		if s.AttributeType != "Enumeration" || len(s.AllowableValues) != 2 {
			t.Fatalf("expected BiosRegistry enrichment on %s, got %+v", s.Name, s)
		}
	}
	job, err := drv.ApplyBIOSSettings(ctx, ep, map[string]any{"ProcVirtualization": "Disabled"})
	if err != nil || job.ID == "" {
		t.Fatalf("ApplyBIOSSettings = %+v, err=%v", job, err)
	}
	polled, err := drv.PollJob(ctx, ep, job.ID)
	if err != nil || polled.State != "Completed" {
		t.Fatalf("PollJob = %+v, err=%v", polled, err)
	}

	// Firmware inventory + SimpleUpdate
	fws, err := drv.GetFirmwareComponents(ctx, ep)
	if err != nil || len(fws) != 2 {
		t.Fatalf("GetFirmwareComponents = %+v, err=%v", fws, err)
	}
	fwJob, err := drv.UpdateFirmware(ctx, ep, "https://media.local/BIOS_2.19.0.EXE", nil)
	if err != nil || fwJob.ID == "" {
		t.Fatalf("UpdateFirmware = %+v, err=%v", fwJob, err)
	}

	// PERC RAID volume creation
	raidJob, err := drv.ApplyRAIDConfig(ctx, ep, map[string]any{
		"logical_disks": []any{map[string]any{"raid_level": "1", "size_gb": "MAX"}},
	})
	if err != nil || raidJob.ID == "" {
		t.Fatalf("ApplyRAIDConfig = %+v, err=%v", raidJob, err)
	}

	// Verify Redfish X-Auth-Token session was created ONCE and reused across all calls!
	if idracBMC.sessionCreates != 1 {
		t.Fatalf("expected 1 cached Redfish session across all calls, got %d", idracBMC.sessionCreates)
	}

	// Verify Driver.Close gracefully logs out cached sessions (prevents iDRAC session leaks!)
	if err := drv.Close(ctx); err != nil {
		t.Fatalf("drv.Close: %v", err)
	}
	if idracBMC.sessionDeletes != 1 {
		t.Fatalf("expected 1 session DELETE on Close, got %d", idracBMC.sessionDeletes)
	}
}

func TestSessionReauthAndLyingBMCRecovery(t *testing.T) {
	ctx := context.Background()
	idracBMC := newFakeIDRAC()
	idracBMC.powerState = "On"
	idracBMC.expireTokenOnce = true      // Force 401 token expiry -> auto re-auth
	idracBMC.ignoreBootPatchCount = 1    // First PATCH silently dropped -> verify catches & retries
	idracBMC.ignoreInsertCount = 2       // First 2 InsertMedia silently dropped -> triggers Dell Manager.Reset -> attempt 3 succeeds!
	idracBMC.ignoreGracefulOff = true    // Host ignores ACPI GracefulShutdown -> escalates to ForceOff

	drv := redfish.New(
		redfish.WithTransport(idracBMC),
		redfish.WithVerifyPolicy(3, time.Millisecond),
		redfish.WithBMCResetWait(time.Millisecond),
	)
	ep := bmc.Endpoint{
		Address:    "idrac-redfish://10.0.0.10/redfish/v1/Systems/System.Embedded.1",
		Username:   "root",
		Password:   "calvin",
		VendorHint: "idrac-redfish",
	}

	// 1. 401 session expiry triggers transparent re-authentication
	if _, err := drv.GetPowerState(ctx, ep); err != nil {
		t.Fatalf("GetPowerState with token refresh: %v", err)
	}
	if idracBMC.sessionCreates != 2 {
		t.Fatalf("expected 2 session creates (initial + re-auth after 401), got %d", idracBMC.sessionCreates)
	}

	// 2. Lying BMC drops first boot override -> read-back verify retries and succeeds
	if err := drv.SetBootDevice(ctx, ep, bmc.BootConfig{Device: "cdrom", Mode: "uefi"}); err != nil {
		t.Fatalf("SetBootDevice recovery: %v", err)
	}
	if idracBMC.bootTarget != "Cd" {
		t.Fatalf("expected bootTarget=Cd after retry, got %q", idracBMC.bootTarget)
	}

	// 3. Wedged iDRAC virtual media -> read-back verify triggers Manager.Reset -> attempt 3 mounts!
	if err := drv.AttachVirtualMedia(ctx, ep, "cdrom", "https://media.local/ipa.iso"); err != nil {
		t.Fatalf("AttachVirtualMedia with iDRAC Manager.Reset recovery: %v", err)
	}
	if idracBMC.bmcResetCount != 1 || !idracBMC.cdInserted {
		t.Fatalf("expected 1 Manager.Reset and mounted CD, got resets=%d inserted=%v", idracBMC.bmcResetCount, idracBMC.cdInserted)
	}

	// 4. Ignored soft power off escalates automatically to ForceOff
	if err := drv.SetPowerState(ctx, ep, "soft power off"); err != nil {
		t.Fatalf("SetPowerState(soft power off) escalation: %v", err)
	}
	if idracBMC.powerState != "Off" {
		t.Fatalf("expected powerState=Off after ForceOff escalation, got %q", idracBMC.powerState)
	}
}

func TestSessionFallbackToBasicAuth(t *testing.T) {
	ctx := context.Background()
	idracBMC := newFakeIDRAC()
	idracBMC.supportSessions = false // BMC returns 404 on SessionService/Sessions

	drv := redfish.New(
		redfish.WithTransport(idracBMC),
		redfish.WithVerifyPolicy(2, time.Millisecond),
	)
	ep := bmc.Endpoint{
		Address:  "redfish://10.0.0.12/redfish/v1/Systems/System.Embedded.1",
		Username: "admin",
		Password: "password",
	}

	if err := drv.Validate(ctx, ep); err != nil {
		t.Fatalf("Validate with Basic Auth fallback: %v", err)
	}
	if _, err := drv.GetHealth(ctx, ep); err != nil {
		t.Fatalf("GetHealth with Basic Auth fallback: %v", err)
	}
}
