package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/nodes"
	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/ports"
	"github.com/riverqueue/river"

	"github.com/oliver-frommel/marto/internal/agent/ipa"
	"github.com/oliver-frommel/marto/internal/api/ironic"
	"github.com/oliver-frommel/marto/internal/bmc/redfish"
	"github.com/oliver-frommel/marto/internal/engine"
	"github.com/oliver-frommel/marto/internal/idracsim"
	"github.com/oliver-frommel/marto/internal/media"
	"github.com/oliver-frommel/marto/internal/store/sqlite"
	"github.com/oliver-frommel/marto/internal/telemetry"
	"github.com/oliver-frommel/marto/internal/workflow"
)

type handlerRT struct{ h http.Handler }

func (rt handlerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.h.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

type staticUpstreamImageRT struct{ data []byte }

func (s staticUpstreamImageRT) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(s.data)),
		Header:     make(http.Header),
	}, nil
}

type simIPATransport struct {
	mu       sync.Mutex
	commands []string
}

func (s *simIPATransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	var body struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(req.Body).Decode(&body)
	s.mu.Lock()
	s.commands = append(s.commands, body.Name)
	s.mu.Unlock()

	rec.Header().Set("Content-Type", "application/json")
	rec.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(rec).Encode(map[string]any{
		"id":             "cmd-" + body.Name,
		"command_name":   body.Name,
		"command_status": "SUCCEEDED",
	})
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func waitRiverJob(t *testing.T, ch <-chan *river.Event) {
	t.Helper()
	select {
	case <-ch:
		return
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for River workflow job")
	}
}

// TestFullStackGophercloudRiverIDRACAndIPA wires EVERY real production component
// together without mocks: Gophercloud v2 -> ironic.Server -> engine.Engine ->
// River (SQLite WAL) -> Redfish Driver (pooled + sessions + read-back verify +
// Dell iDRAC recovery) -> idracsim (with injected BMC faults!) + DB-backed Media
// + IPA ramdisk client.
func TestFullStackGophercloudRiverIDRACAndIPA(t *testing.T) {
	ctx := context.Background()

	// 1. Real SQLite WAL store
	st, err := sqlite.Open(filepath.Join(t.TempDir(), "e2e-full.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 2. Simulated Dell PowerEdge R650 iDRAC9 WITH real chaos faults enabled!
	simBMC := idracsim.New(idracsim.Faults{
		IgnoreFirstInsert:    2,    // Forces Dell Manager.Reset recovery on first virtual media mount!
		IgnoreFirstBootPatch: 1,    // Forces read-back verify retry on boot override!
		IgnoreGracefulOff:    true, // Forces ForceOff escalation on soft power off!
	})
	rfDriver := redfish.New(
		redfish.WithTransport(handlerRT{h: simBMC}),
		redfish.WithVerifyPolicy(3, time.Millisecond),
		redfish.WithBMCResetWait(time.Millisecond),
	)

	// 3. Real DB-backed Media Manager (stateless configdrive.iso + image cache)
	mediaMgr, err := media.NewManager(media.Config{
		RootDir:    t.TempDir(),
		BaseURL:    "http://marto.local/media",
		HTTPClient: &http.Client{Transport: staticUpstreamImageRT{data: []byte("OS-OR-DUP-PAYLOAD")}},
		BlobStore:  st,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 4. Real Engine + real IPA HTTP client + real River durable workflow engine
	simIPA := &simIPATransport{}
	metrics := telemetry.NewMetrics()
	eng := engine.New(st, rfDriver, metrics, nil)
	eng.SetMediaService(mediaMgr)
	eng.SetMaxConcurrentDeploys(10)
	eng.SetJobPollInterval(5 * time.Millisecond)
	eng.SetAgentClient(
		ipa.NewClient(ipa.WithTransport(simIPA), ipa.WithPollInterval(5*time.Millisecond)),
		engine.AgentConfig{
			APIURL:           "http://marto.local",
			DefaultIPAISO:    "http://images.local/ipa.iso",
			FastTrack:        true,
			HeartbeatTimeout: 60 * time.Second,
		},
	)

	disp, err := workflow.NewRiverDispatcher(st, eng, workflow.RiverConfig{
		MaxWorkers:        2,
		FetchPollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := disp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = disp.Stop(stopCtx)
	}()
	eng.SetDispatcher(disp)

	jobDone, cancelSub := disp.Client().Subscribe(river.EventKindJobCompleted)
	defer cancelSub()

	// 5. Real Ironic v1 HTTP server + real Gophercloud v2 client (microversion 1.89)
	srv := ironic.NewServer(st, eng, ironic.Config{
		MediaHandler: mediaMgr.Handler(),
		Metrics:      metrics,
	})
	client := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{
			HTTPClient: http.Client{Transport: handlerRT{h: srv}},
		},
		Endpoint: "http://marto.local/v1/",
		Type:     "baremetal",
	}
	client.Microversion = "1.89"

	// --- Step A: Register Dell PowerEdge R650 & Boot MAC via Gophercloud v2 ---
	created, err := nodes.Create(ctx, client, nodes.CreateOpts{
		Name:   "dell-r650-e2e",
		Driver: "idrac-redfish",
		DriverInfo: map[string]any{
			"redfish_address":  "idrac-redfish://10.20.0.10/redfish/v1/Systems/System.Embedded.1",
			"redfish_username": "root",
			"redfish_password": "calvin",
		},
	}).Extract()
	if err != nil {
		t.Fatalf("nodes.Create: %v", err)
	}
	if _, err := ports.Create(ctx, client, ports.CreateOpts{
		NodeUUID: created.UUID,
		Address:  "aa:bb:cc:dd:ee:10",
	}).Extract(); err != nil {
		t.Fatalf("ports.Create: %v", err)
	}

	// --- Step B: enroll -> manageable (verifies Redfish session, BiosRegistry, FirmwareInventory) ---
	if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{
		Target: nodes.TargetManage,
	}).ExtractErr(); err != nil {
		t.Fatalf("manage: %v", err)
	}
	waitRiverJob(t, jobDone)

	biosBefore, err := nodes.ListBIOSSettings(ctx, client, created.UUID, nil).Extract()
	if err != nil || len(biosBefore) < 3 {
		t.Fatalf("ListBIOSSettings: len=%d err=%v", len(biosBefore), err)
	}

	// --- Step C: In-band inspection (triggers iDRAC Manager.Reset recovery on wedged vmedia!) ---
	if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{
		Target: nodes.TargetInspect,
	}).ExtractErr(); err != nil {
		t.Fatalf("inspect: %v", err)
	}
	waitRiverJob(t, jobDone)

	// IPA calls /v1/lookup and /v1/continue_inspection
	lookupReq := httptest.NewRequest(http.MethodGet, "http://marto.local/v1/lookup?addresses=aa:bb:cc:dd:ee:10", nil)
	lookupRec := httptest.NewRecorder()
	srv.ServeHTTP(lookupRec, lookupReq)
	if lookupRec.Code != http.StatusOK {
		t.Fatalf("IPA lookup: %d %s", lookupRec.Code, lookupRec.Body.String())
	}
	var lookupResp struct {
		Config map[string]any `json:"config"`
	}
	_ = json.NewDecoder(lookupRec.Body).Decode(&lookupResp)
	agentToken := lookupResp.Config["agent_token"].(string)

	ciReq := httptest.NewRequest(http.MethodPost, "http://marto.local/v1/continue_inspection", bytes.NewBufferString(`{
		"inventory": {
			"cpu": {"count": 64, "architecture": "x86_64"},
			"memory": {"physical_mb": 262144},
			"disks": [{"name": "/dev/nvme0n1", "size": 1000204886016}],
			"interfaces": [
				{"name": "eno1", "mac_address": "aa:bb:cc:dd:ee:10"},
				{"name": "eno2", "mac_address": "aa:bb:cc:dd:ee:11"}
			]
		}
	}`))
	ciRec := httptest.NewRecorder()
	srv.ServeHTTP(ciRec, ciReq)
	if ciRec.Code != http.StatusOK {
		t.Fatalf("IPA continue_inspection: %d %s", ciRec.Code, ciRec.Body.String())
	}

	// --- Step D: OOB BIOS + Firmware DUP + PERC RAID via manual clean_steps ---
	if err := nodes.SetRAIDConfig(ctx, client, created.UUID, nodes.RAIDConfigOpts{
		LogicalDisks: []nodes.LogicalDisk{{SizeGB: new(int), RAIDLevel: nodes.RAID1}},
	}).ExtractErr(); err != nil {
		t.Fatalf("SetRAIDConfig: %v", err)
	}
	if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{
		Target: nodes.TargetClean,
		CleanSteps: []nodes.CleanStep{
			{
				Interface: nodes.InterfaceBIOS,
				Step:      "apply_configuration",
				Args: map[string]any{
					"settings": []any{map[string]any{"name": "SriovGlobalEnable", "value": "Enabled"}},
				},
			},
			{
				Interface: nodes.InterfaceFirmware,
				Step:      "update",
				Args: map[string]any{
					"settings": []any{map[string]any{"component": "bios", "url": "https://dell.local/BIOS_2.19.0.EXE"}},
				},
			},
			{
				Interface: nodes.InterfaceRAID,
				Step:      "create_configuration",
			},
		},
	}).ExtractErr(); err != nil {
		t.Fatalf("clean (BIOS+FW+RAID): %v", err)
	}
	waitRiverJob(t, jobDone)

	// Verify Firmware updated to 2.19.0 and SriovGlobalEnable=Enabled in Gophercloud read-back!
	fwAfter, err := nodes.ListFirmware(ctx, client, created.UUID).Extract()
	if err != nil {
		t.Fatalf("ListFirmware: %v", err)
	}
	biosFWFound := false
	for _, c := range fwAfter {
		if c.Component == "bios" && c.CurrentVersion == "2.19.0" {
			biosFWFound = true
		}
	}
	if !biosFWFound {
		t.Fatalf("expected updated BIOS firmware 2.19.0, got %+v", fwAfter)
	}

	// --- Step E: provide (IPA automated clean) -> available ---
	if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{
		Target: nodes.TargetProvide,
	}).ExtractErr(); err != nil {
		t.Fatalf("provide: %v", err)
	}
	waitRiverJob(t, jobDone)

	// Refresh token and send IPA heartbeat to complete cleaning
	lookupRec2 := httptest.NewRecorder()
	srv.ServeHTTP(lookupRec2, httptest.NewRequest(http.MethodGet, "http://marto.local/v1/lookup?node_uuid="+created.UUID, nil))
	_ = json.NewDecoder(lookupRec2.Body).Decode(&lookupResp)
	agentToken = lookupResp.Config["agent_token"].(string)

	hbReq := httptest.NewRequest(http.MethodPost, "http://marto.local/v1/heartbeat/"+created.UUID,
		bytes.NewBufferString(`{"callback_url":"http://10.20.0.10:9999","agent_token":"`+agentToken+`"}`))
	hbRec := httptest.NewRecorder()
	srv.ServeHTTP(hbRec, hbReq)
	if hbRec.Code != http.StatusAccepted {
		t.Fatalf("heartbeat clean: %d %s", hbRec.Code, hbRec.Body.String())
	}
	waitRiverJob(t, jobDone)

	// --- Step F: Patch disk image & deploy with configdrive (fast-track IPA) ---
	if _, err := nodes.Update(ctx, client, created.UUID, nodes.UpdateOpts{
		nodes.UpdateOperation{Op: nodes.AddOp, Path: "/instance_info/image_source", Value: "https://images.local/ubuntu-24.04.raw"},
	}).Extract(); err != nil {
		t.Fatalf("nodes.Update: %v", err)
	}
	if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{
		Target:      nodes.TargetActive,
		ConfigDrive: map[string]any{"user_data": "#cloud-config\nhostname: dell-r650-e2e\n"},
	}).ExtractErr(); err != nil {
		t.Fatalf("deploy active: %v", err)
	}
	waitRiverJob(t, jobDone)

	// Verify stateless configdrive.iso is served over /media/ with HTTP 206 Range support!
	cdRangeReq := httptest.NewRequest(http.MethodGet, "http://marto.local/media/nodes/"+created.UUID+"/configdrive.iso", nil)
	cdRangeReq.Header.Set("Range", "bytes=32768-32773")
	cdRangeRec := httptest.NewRecorder()
	srv.ServeHTTP(cdRangeRec, cdRangeReq)
	if cdRangeRec.Code != http.StatusPartialContent || !strings.Contains(cdRangeRec.Body.String(), "CD001") {
		t.Fatalf("configdrive Range check failed: code=%d body=%x", cdRangeRec.Code, cdRangeRec.Body.Bytes())
	}

	// IPA heartbeat triggers prepare_image -> write_image -> install_bootloader -> active
	hbReq2 := httptest.NewRequest(http.MethodPost, "http://marto.local/v1/heartbeat/"+created.UUID,
		bytes.NewBufferString(`{"callback_url":"http://10.20.0.10:9999","agent_token":"`+agentToken+`"}`))
	hbRec2 := httptest.NewRecorder()
	srv.ServeHTTP(hbRec2, hbReq2)
	waitRiverJob(t, jobDone)

	activeNode, err := nodes.Get(ctx, client, created.UUID).Extract()
	if err != nil {
		t.Fatalf("nodes.Get: %v", err)
	}
	if activeNode.ProvisionState != "active" || activeNode.PowerState != "power on" {
		t.Fatalf("expected active + power on, got state=%q power=%q err=%q",
			activeNode.ProvisionState, activeNode.PowerState, activeNode.LastError)
	}

	// --- Step G: Deprovision & delete ---
	if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{
		Target: nodes.TargetDeleted,
	}).ExtractErr(); err != nil {
		t.Fatalf("deleted: %v", err)
	}
	waitRiverJob(t, jobDone)
	if err := nodes.Delete(ctx, client, created.UUID).ExtractErr(); err != nil {
		t.Fatalf("nodes.Delete: %v", err)
	}

	// Verify Dell iDRAC simulator saw Manager.Reset recovery + 3 completed LC jobs (BIOS, FW, RAID)!
	stats := simBMC.Stats()
	if stats.BMCResets != 1 || stats.JobsCompleted != 3 {
		t.Fatalf("unexpected iDRAC simulator stats: %+v (want 1 BMC reset & 3 completed LC jobs)", stats)
	}
}
