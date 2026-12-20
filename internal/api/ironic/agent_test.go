package ironic_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sarcastic-metal/sarcastic/internal/agent/ipa"
	"github.com/sarcastic-metal/sarcastic/internal/api/ironic"
	"github.com/sarcastic-metal/sarcastic/internal/bmc/mock"
	"github.com/sarcastic-metal/sarcastic/internal/domain"
	"github.com/sarcastic-metal/sarcastic/internal/engine"
	"github.com/sarcastic-metal/sarcastic/internal/media"
	"github.com/sarcastic-metal/sarcastic/internal/store/memory"
	"github.com/sarcastic-metal/sarcastic/internal/telemetry"
)

// fakeIPARamdisk simulates an in-band Ironic Python Agent listening on :9999/v1/commands.
type fakeIPARamdisk struct {
	mu       sync.Mutex
	executed []string
	params   map[string]map[string]any
}

func newFakeIPA() *fakeIPARamdisk {
	return &fakeIPARamdisk{params: make(map[string]map[string]any)}
}

func (f *fakeIPARamdisk) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	f.mu.Lock()
	defer f.mu.Unlock()

	if req.Method == http.MethodPost && req.URL.Path == "/v1/commands" {
		var body struct {
			Name   string         `json:"name"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		f.executed = append(f.executed, body.Name)
		f.params[body.Name] = body.Params
		rec.Header().Set("Content-Type", "application/json")
		rec.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(rec).Encode(map[string]any{
			"id":             "cmd-" + body.Name,
			"command_name":   body.Name,
			"command_status": "SUCCEEDED",
			"command_result": map[string]any{"ok": true},
		})
	} else {
		rec.WriteHeader(http.StatusNotFound)
	}
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

type staticImgTransport struct{ payload []byte }

func (s staticImgTransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(s.payload)),
		Header:     make(http.Header),
	}, nil
}

func TestIPAInspectionCleaningAndDiskImageDeployEndToEnd(t *testing.T) {
	st := memory.New()
	drv := mock.New()
	fakeIPA := newFakeIPA()
	mediaMgr, err := media.NewManager(media.Config{
		RootDir:    t.TempDir(),
		BaseURL:    "https://sarcastic.local/media",
		HTTPClient: &http.Client{Transport: staticImgTransport{payload: []byte("UBUNTU-RAW-DISK-IMAGE")}},
	})
	if err != nil {
		t.Fatal(err)
	}

	eng := engine.New(st, drv, telemetry.NewMetrics(), nil)
	eng.SetMediaService(mediaMgr)
	eng.SetAgentClient(
		ipa.NewClient(ipa.WithTransport(fakeIPA), ipa.WithPollInterval(5*time.Millisecond)),
		engine.AgentConfig{
			APIURL:           "https://sarcastic.local",
			DefaultIPAISO:    "https://images.local/ironic-python-agent.iso",
			FastTrack:        true,
			HeartbeatTimeout: 60 * time.Second,
		},
	)

	// Enable Basic Auth on the server to verify IPA endpoints (/v1/lookup, /v1/heartbeat, /v1/continue_inspection)
	// work without BMO Basic Auth credentials!
	srv := ironic.NewServer(st, eng, ironic.Config{
		BasicAuthUser: "bmo",
		BasicAuthPass: "secret",
	})
	bmoAuth := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://sarcastic.local"+path, bytes.NewBufferString(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.SetBasicAuth("bmo", "secret")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Register Dell node & boot MAC port
	rec := bmoAuth(http.MethodPost, "/v1/nodes", `{
		"name":"dell-r650-ipa",
		"driver":"idrac-redfish",
		"boot_mode":"uefi",
		"driver_info":{"redfish_address":"idrac-redfish://10.0.0.88"},
		"properties":{"root_device":{"rotational":false}}
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create node: %d %s", rec.Code, rec.Body.String())
	}
	var node domain.Node
	_ = json.NewDecoder(rec.Body).Decode(&node)

	pRec := bmoAuth(http.MethodPost, "/v1/ports", `{"node_uuid":"`+node.UUID+`","address":"aa:bb:cc:dd:ee:88"}`)
	if pRec.Code != http.StatusCreated {
		t.Fatalf("create port: %d %s", pRec.Code, pRec.Body.String())
	}

	// 2. enroll -> manageable -> inspect (enters inspect wait after booting IPA virtual media)
	bmoAuth(http.MethodPut, "/v1/nodes/"+node.UUID+"/states/provision", `{"target":"manage"}`)
	eng.Wait()
	if r := bmoAuth(http.MethodPut, "/v1/nodes/"+node.UUID+"/states/provision", `{"target":"inspect"}`); r.Code != http.StatusAccepted {
		t.Fatalf("inspect: %d %s", r.Code, r.Body.String())
	}
	eng.Wait()

	// Verify node is in inspect wait
	getRec := bmoAuth(http.MethodGet, "/v1/nodes/"+node.UUID, "")
	_ = json.NewDecoder(getRec.Body).Decode(&node)
	if node.ProvisionState != domain.StateInspectWait {
		t.Fatalf("expected inspect wait, got %s", node.ProvisionState)
	}

	// 3. IPA calls GET /v1/lookup?addresses=aa:bb:cc:dd:ee:88 (no BMO Basic Auth!)
	lookupRec := doRequest(srv, http.MethodGet, "/v1/lookup?addresses=aa:bb:cc:dd:ee:88", "", nil)
	if lookupRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/lookup = %d: %s", lookupRec.Code, lookupRec.Body.String())
	}
	var lookupResp struct {
		Node   map[string]any `json:"node"`
		Config map[string]any `json:"config"`
	}
	_ = json.NewDecoder(lookupRec.Body).Decode(&lookupResp)
	token, _ := lookupResp.Config["agent_token"].(string)
	if token == "" || lookupResp.Node["uuid"] != node.UUID {
		t.Fatalf("unexpected lookup response: %+v", lookupResp)
	}

	// 4. IPA posts built-in inspection payload to /v1/continue_inspection
	inspectPayload := `{
		"inventory": {
			"cpu": {"count": 64, "architecture": "x86_64"},
			"memory": {"physical_mb": 262144},
			"disks": [{"name": "/dev/nvme0n1", "size": 960197124096}],
			"interfaces": [
				{"name": "eno1", "mac_address": "aa:bb:cc:dd:ee:88"},
				{"name": "eno2", "mac_address": "aa:bb:cc:dd:ee:89"}
			]
		},
		"plugin_data": {"lldp": {}}
	}`
	ciRec := doRequest(srv, http.MethodPost, "/v1/continue_inspection", inspectPayload, nil)
	if ciRec.Code != http.StatusOK {
		t.Fatalf("POST /v1/continue_inspection = %d: %s", ciRec.Code, ciRec.Body.String())
	}

	// Verify node returned to manageable, inventory stored, properties populated, and 2nd NIC auto-created
	invRec := bmoAuth(http.MethodGet, "/v1/nodes/"+node.UUID+"/inventory", "")
	if invRec.Code != http.StatusOK || !strings.Contains(invRec.Body.String(), "262144") {
		t.Fatalf("GET /inventory = %d: %s", invRec.Code, invRec.Body.String())
	}
	portsRec := bmoAuth(http.MethodGet, "/v1/nodes/"+node.UUID+"/ports", "")
	var portList struct {
		Ports []domain.Port `json:"ports"`
	}
	_ = json.NewDecoder(portsRec.Body).Decode(&portList)
	if len(portList.Ports) != 2 {
		t.Fatalf("expected 2 ports after inspection auto-discovery, got %d", len(portList.Ports))
	}

	// 5. Provide (automated cleaning via IPA!) -> clean wait -> IPA heartbeat -> available
	if r := bmoAuth(http.MethodPut, "/v1/nodes/"+node.UUID+"/states/provision", `{"target":"provide"}`); r.Code != http.StatusAccepted {
		t.Fatalf("provide: %d %s", r.Code, r.Body.String())
	}
	eng.Wait()

	// Bad agent_token is rejected with 401
	badHB := doRequest(srv, http.MethodPost, "/v1/heartbeat/"+node.UUID, `{"callback_url":"http://10.0.0.88:9999","agent_token":"wrong"}`, nil)
	if badHB.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong agent_token, got %d", badHB.Code)
	}

	// Valid IPA heartbeat triggers clean.erase_devices_metadata and completes to available
	// Fetch latest token from lookup (since bootIPARamdisk issued a fresh token on provide)
	lookup2 := doRequest(srv, http.MethodGet, "/v1/lookup?node_uuid="+node.UUID, "", nil)
	_ = json.NewDecoder(lookup2.Body).Decode(&lookupResp)
	token = lookupResp.Config["agent_token"].(string)

	hbRec := doRequest(srv, http.MethodPost, "/v1/heartbeat/"+node.UUID, `{"callback_url":"http://10.0.0.88:9999","agent_token":"`+token+`"}`, nil)
	if hbRec.Code != http.StatusAccepted {
		t.Fatalf("heartbeat during cleaning: %d %s", hbRec.Code, hbRec.Body.String())
	}
	eng.Wait()

	getRec = bmoAuth(http.MethodGet, "/v1/nodes/"+node.UUID, "")
	_ = json.NewDecoder(getRec.Body).Decode(&node)
	if node.ProvisionState != domain.StateAvailable {
		t.Fatalf("expected available after IPA cleaning, got %s (err=%v)", node.ProvisionState, node.LastError)
	}

	// 6. Patch disk image_source and deploy via IPA (fast-track reuses running IPA!)
	bmoAuth(http.MethodPatch, "/v1/nodes/"+node.UUID, `[
		{"op":"add","path":"/instance_info/image_source","value":"https://images.local/ubuntu.raw"},
		{"op":"add","path":"/instance_info/image_disk_format","value":"raw"}
	]`)
	if r := bmoAuth(http.MethodPut, "/v1/nodes/"+node.UUID+"/states/provision", `{
		"target":"active",
		"configdrive":{"user_data":"#cloud-config\nhostname: dell-r650-ipa\n"}
	}`); r.Code != http.StatusAccepted {
		t.Fatalf("deploy active: %d %s", r.Code, r.Body.String())
	}
	eng.Wait()

	// Node is now in wait call-back; IPA heartbeats and executes prepare_image -> write_image -> install_bootloader
	hb2 := doRequest(srv, http.MethodPost, "/v1/heartbeat/"+node.UUID, `{"callback_url":"http://10.0.0.88:9999","agent_token":"`+token+`"}`, nil)
	if hb2.Code != http.StatusAccepted {
		t.Fatalf("heartbeat during deploy: %d %s", hb2.Code, hb2.Body.String())
	}
	eng.Wait()

	getRec = bmoAuth(http.MethodGet, "/v1/nodes/"+node.UUID, "")
	_ = json.NewDecoder(getRec.Body).Decode(&node)
	if node.ProvisionState != domain.StateActive {
		t.Fatalf("expected active after IPA disk deploy, got %s (err=%v)", node.ProvisionState, node.LastError)
	}

	// Verify exact sequence of IPA commands dispatched
	wantCmds := []string{
		"clean.erase_devices_metadata",
		"standby.prepare_image",
		"deploy.write_image",
		"deploy.install_bootloader",
	}
	fakeIPA.mu.Lock()
	gotCmds := append([]string(nil), fakeIPA.executed...)
	fakeIPA.mu.Unlock()
	if strings.Join(gotCmds, ",") != strings.Join(wantCmds, ",") {
		t.Fatalf("IPA commands = %v, want %v", gotCmds, wantCmds)
	}
}

func TestIPADeployAbort1110(t *testing.T) {
	st := memory.New()
	eng := engine.New(st, mock.New(), telemetry.NewMetrics(), nil)
	eng.SetAgentClient(ipa.NewClient(ipa.WithTransport(newFakeIPA())), engine.AgentConfig{
		DefaultIPAISO:    "https://images.local/ipa.iso",
		HeartbeatTimeout: 60 * time.Second,
	})
	srv := ironic.NewServer(st, eng, ironic.Config{})

	rec := doRequest(srv, http.MethodPost, "/v1/nodes", `{
		"driver":"idrac-redfish",
		"driver_info":{"redfish_address":"idrac-redfish://10.0.0.99"},
		"instance_info":{"image_source":"https://images.local/os.raw"},
		"automated_clean":false
	}`, nil)
	var node domain.Node
	_ = json.NewDecoder(rec.Body).Decode(&node)

	for _, verb := range []string{"manage", "provide", "active"} {
		doRequest(srv, http.MethodPut, "/v1/nodes/"+node.UUID+"/states/provision", `{"target":"`+verb+`"}`, nil)
		eng.Wait()
	}

	// Node is in wait call-back; send abort (microversion 1.110)
	abRec := doRequest(srv, http.MethodPut, "/v1/nodes/"+node.UUID+"/states/provision", `{"target":"abort"}`, map[string]string{
		ironic.HeaderIronicMicroversion: "1.110",
	})
	if abRec.Code != http.StatusAccepted {
		t.Fatalf("PUT abort = %d: %s", abRec.Code, abRec.Body.String())
	}

	getRec := doRequest(srv, http.MethodGet, "/v1/nodes/"+node.UUID, "", nil)
	_ = json.NewDecoder(getRec.Body).Decode(&node)
	if node.ProvisionState != domain.StateDeployFailed {
		t.Fatalf("expected deploy failed after abort, got %s", node.ProvisionState)
	}
}
