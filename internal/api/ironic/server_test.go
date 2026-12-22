package ironic_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/oliver-frommel/marto/internal/api/ironic"
	"github.com/oliver-frommel/marto/internal/bmc/mock"
	"github.com/oliver-frommel/marto/internal/domain"
	"github.com/oliver-frommel/marto/internal/engine"
	"github.com/oliver-frommel/marto/internal/store/memory"
	"github.com/oliver-frommel/marto/internal/telemetry"
)

func newTestStack(cfg ironic.Config) (*ironic.Server, *engine.Engine) {
	st := memory.New()
	if cfg.Metrics == nil {
		cfg.Metrics = telemetry.NewMetrics()
	}
	eng := engine.New(st, mock.New(), cfg.Metrics, nil)
	return ironic.NewServer(st, eng, cfg), eng
}

func doRequest(h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	var buf *bytes.Buffer
	if body != "" {
		buf = bytes.NewBufferString(body)
	} else {
		buf = &bytes.Buffer{}
	}
	req := httptest.NewRequest(method, "http://marto.local"+path, buf)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestVersionDiscoveryAndMicroversions(t *testing.T) {
	srv, _ := newTestStack(ironic.Config{})

	rec := doRequest(srv, http.MethodGet, "/v1", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1 status = %d, want 200", rec.Code)
	}
	var body struct {
		ID      string `json:"id"`
		Version struct {
			MinVersion string `json:"min_version"`
			Version    string `json:"version"`
		} `json:"version"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode /v1: %v", err)
	}
	if body.ID != "v1" || body.Version.MinVersion != "1.1" || body.Version.Version != "1.110" {
		t.Fatalf("unexpected /v1 payload: %+v", body)
	}

	rec2 := doRequest(srv, http.MethodGet, "/v1/nodes", "", map[string]string{
		ironic.HeaderIronicMicroversion: "1.89",
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /v1/nodes status = %d, want 200", rec2.Code)
	}
	if got := rec2.Header().Get(ironic.HeaderIronicMicroversion); got != "1.89" {
		t.Fatalf("echoed microversion = %q, want 1.89", got)
	}

	rec3 := doRequest(srv, http.MethodGet, "/v1/nodes", "", map[string]string{
		ironic.HeaderIronicMicroversion: "1.999",
	})
	if rec3.Code != http.StatusNotAcceptable {
		t.Fatalf("status = %d, want 406", rec3.Code)
	}
	var errEnv struct {
		ErrorMessage string `json:"error_message"`
	}
	if err := json.NewDecoder(rec3.Body).Decode(&errEnv); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	var inner map[string]any
	if err := json.Unmarshal([]byte(errEnv.ErrorMessage), &inner); err != nil {
		t.Fatalf("error_message is not JSON-encoded string: %q", errEnv.ErrorMessage)
	}
	if inner["faultcode"] != "Client" {
		t.Fatalf("expected faultcode=Client, got %+v", inner)
	}
}

func TestBasicAuthAndMetrics(t *testing.T) {
	srv, _ := newTestStack(ironic.Config{
		BasicAuthUser: "metal3",
		BasicAuthPass: "secret",
	})

	if rec := doRequest(srv, http.MethodGet, "/v1/nodes", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without credentials, got %d", rec.Code)
	}
	// /metrics, /healthz, and /readyz bypass basic auth
	mRec := doRequest(srv, http.MethodGet, "/metrics", "", nil)
	if mRec.Code != http.StatusOK || !strings.Contains(mRec.Body.String(), "marto_http_requests_total") {
		t.Fatalf("unexpected /metrics response: code=%d body=%s", mRec.Code, mRec.Body.String())
	}
	if rRec := doRequest(srv, http.MethodGet, "/readyz", "", nil); rRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /readyz without auth, got %d", rRec.Code)
	}

	// Failing readinessCheck returns 503 on /readyz while /healthz remains 200
	unreadySrv, _ := newTestStack(ironic.Config{
		BasicAuthUser: "metal3",
		BasicAuthPass: "secret",
		ReadinessCheck: func(_ context.Context) error {
			return errors.New("database unreachable")
		},
	})
	if hRec := doRequest(unreadySrv, http.MethodGet, "/healthz", "", nil); hRec.Code != http.StatusOK {
		t.Fatalf("expected /healthz 200 when unready, got %d", hRec.Code)
	}
	if rRec := doRequest(unreadySrv, http.MethodGet, "/readyz", "", nil); rRec.Code != http.StatusServiceUnavailable || !strings.Contains(rRec.Body.String(), "database unreachable") {
		t.Fatalf("expected /readyz 503 with reason, got %d %s", rRec.Code, rRec.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "http://marto.local/v1/nodes", nil)
	req.SetBasicAuth("metal3", "secret")
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid basic auth, got %d", rec2.Code)
	}
}

func TestFullProvisionPowerVMediaBIOSFirmwareAndRAIDLifecycle(t *testing.T) {
	srv, eng := newTestStack(ironic.Config{})

	// 1. Create Dell iDRAC Redfish node
	createPayload := `{"name":"dell-worker-0","driver":"idrac-redfish","driver_info":{"redfish_address":"https://10.0.0.10"}}`
	rec := doRequest(srv, http.MethodPost, "/v1/nodes", createPayload, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/nodes = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	var node domain.Node
	if err := json.NewDecoder(rec.Body).Decode(&node); err != nil {
		t.Fatal(err)
	}

	// 2. Transition enroll -> manageable (verifies BMC, populates BIOS, firmware & health)
	if r := doRequest(srv, http.MethodPut, "/v1/nodes/"+node.UUID+"/states/provision", `{"target":"manage"}`, nil); r.Code != http.StatusAccepted {
		t.Fatalf("PUT provision manage = %d: %s", r.Code, r.Body.String())
	}
	eng.Wait()

	// Verify node is manageable, health=OK, BIOS and Firmware populated
	getRec := doRequest(srv, http.MethodGet, "/v1/nodes/"+node.UUID, "", nil)
	_ = json.NewDecoder(getRec.Body).Decode(&node)
	if node.ProvisionState != domain.StateManageable || node.Health != domain.HealthOK {
		t.Fatalf("expected manageable+OK, got state=%s health=%s", node.ProvisionState, node.Health)
	}

	biosRec := doRequest(srv, http.MethodGet, "/v1/nodes/"+node.UUID+"/bios", "", nil)
	if biosRec.Code != http.StatusOK || !strings.Contains(biosRec.Body.String(), "BootMode") {
		t.Fatalf("unexpected bios response: %d %s", biosRec.Code, biosRec.Body.String())
	}
	fwRec := doRequest(srv, http.MethodGet, "/v1/nodes/"+node.UUID+"/firmware", "", nil)
	if fwRec.Code != http.StatusOK || !strings.Contains(fwRec.Body.String(), "7.10.50.00") {
		t.Fatalf("unexpected firmware response: %d %s", fwRec.Code, fwRec.Body.String())
	}

	// 3. Virtual Media attach / list / detach (DataImage 1.89 / 1.93)
	vmAttach := `{"device_type":"cdrom","image_url":"https://images.local/data.iso"}`
	if r := doRequest(srv, http.MethodPost, "/v1/nodes/"+node.UUID+"/vmedia", vmAttach, nil); r.Code != http.StatusNoContent {
		t.Fatalf("POST vmedia = %d: %s", r.Code, r.Body.String())
	}
	vmList := doRequest(srv, http.MethodGet, "/v1/nodes/"+node.UUID+"/vmedia", "", nil)
	if vmList.Code != http.StatusOK || !strings.Contains(vmList.Body.String(), "data.iso") {
		t.Fatalf("GET vmedia = %d: %s", vmList.Code, vmList.Body.String())
	}
	if r := doRequest(srv, http.MethodDelete, "/v1/nodes/"+node.UUID+"/vmedia?device_types=cdrom", "", nil); r.Code != http.StatusNoContent {
		t.Fatalf("DELETE vmedia = %d: %s", r.Code, r.Body.String())
	}

	// 4. Target RAID config
	raidPayload := `{"logical_disks":[{"size_gb":"MAX","raid_level":"1"}]}`
	if r := doRequest(srv, http.MethodPut, "/v1/nodes/"+node.UUID+"/states/raid", raidPayload, nil); r.Code != http.StatusNoContent {
		t.Fatalf("PUT raid = %d: %s", r.Code, r.Body.String())
	}

	// 5. Provide -> Available -> Active -> Deleted
	for _, verb := range []string{"provide", "active"} {
		if r := doRequest(srv, http.MethodPut, "/v1/nodes/"+node.UUID+"/states/provision", `{"target":"`+verb+`"}`, nil); r.Code != http.StatusAccepted {
			t.Fatalf("PUT provision %s = %d: %s", verb, r.Code, r.Body.String())
		}
		eng.Wait()
	}

	// Respect disable_power_off (1.95)
	patchRec := doRequest(srv, http.MethodPatch, "/v1/nodes/"+node.UUID, `[{"op":"replace","path":"/disable_power_off","value":true}]`, nil)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH disable_power_off = %d", patchRec.Code)
	}
	if r := doRequest(srv, http.MethodPut, "/v1/nodes/"+node.UUID+"/states/power", `{"target":"power off"}`, nil); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when disable_power_off=true, got %d", r.Code)
	}

	// Re-enable power off, deprovision, and delete node
	_ = doRequest(srv, http.MethodPatch, "/v1/nodes/"+node.UUID, `[{"op":"replace","path":"/disable_power_off","value":false}]`, nil)
	if r := doRequest(srv, http.MethodPut, "/v1/nodes/"+node.UUID+"/states/provision", `{"target":"deleted"}`, nil); r.Code != http.StatusAccepted {
		t.Fatalf("PUT provision deleted = %d: %s", r.Code, r.Body.String())
	}
	eng.Wait()

	if r := doRequest(srv, http.MethodDelete, "/v1/nodes/"+node.UUID, "", nil); r.Code != http.StatusNoContent {
		t.Fatalf("DELETE node = %d: %s", r.Code, r.Body.String())
	}
}
