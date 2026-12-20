package engine_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sarcastic-metal/sarcastic/internal/bmc/mock"
	"github.com/sarcastic-metal/sarcastic/internal/domain"
	"github.com/sarcastic-metal/sarcastic/internal/engine"
	"github.com/sarcastic-metal/sarcastic/internal/media"
	"github.com/sarcastic-metal/sarcastic/internal/store/memory"
	"github.com/sarcastic-metal/sarcastic/internal/telemetry"
)

type staticRoundTripper struct{ body []byte }

func (s staticRoundTripper) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(s.body)),
		Header:     make(http.Header),
	}, nil
}

func TestEngineVerifyFailureRollsBackToEnroll(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	eng := engine.New(st, mock.New(), telemetry.NewMetrics(), nil)

	// Missing driver_info.redfish_address causes Validate to fail during enroll -> manage
	node := &domain.Node{
		UUID:           "33333333-3333-4333-8333-333333333333",
		Driver:         "idrac-redfish",
		DriverInfo:     map[string]any{},
		ProvisionState: domain.StateEnroll,
		CreatedAt:      time.Now().UTC(),
	}
	if err := st.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	if err := eng.ChangeProvisionState(ctx, node.UUID, engine.ProvisionRequest{Target: domain.VerbManage}); err != nil {
		t.Fatalf("ChangeProvisionState: %v", err)
	}
	eng.Wait()

	got, err := st.GetNode(ctx, node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProvisionState != domain.StateEnroll || got.LastError == nil {
		t.Fatalf("expected rollback to enroll with last_error, got state=%s last_error=%v", got.ProvisionState, got.LastError)
	}
}

func TestEnginePowerSyncUpdatesStateAndHealth(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	drv := mock.New()
	eng := engine.New(st, drv, telemetry.NewMetrics(), nil)

	node := &domain.Node{
		UUID:           "44444444-4444-4444-8444-444444444444",
		Driver:         "idrac-redfish",
		DriverInfo:     map[string]any{"redfish_address": "https://10.0.0.44"},
		ProvisionState: domain.StateAvailable,
		PowerState:     domain.PowerUnknown,
		Health:         domain.HealthNone,
		CreatedAt:      time.Now().UTC(),
	}
	if err := st.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}

	eng.SyncAllNodes(ctx)

	got, err := st.GetNode(ctx, node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PowerState != domain.PowerOff || got.Health != domain.HealthOK {
		t.Fatalf("expected power off + health OK after sync, got power=%q health=%q", got.PowerState, got.Health)
	}
}

func TestEngineLiveISOWithConfigDriveAndDeprovision(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	drv := mock.New()
	mediaMgr, err := media.NewManager(media.Config{
		RootDir:    t.TempDir(),
		BaseURL:    "https://sarcastic.local/media",
		HTTPClient: &http.Client{Transport: staticRoundTripper{body: []byte("LIVE-ISO-BYTES")}},
	})
	if err != nil {
		t.Fatal(err)
	}

	eng := engine.New(st, drv, telemetry.NewMetrics(), nil)
	eng.SetMediaService(mediaMgr)

	node := &domain.Node{
		UUID:            "55555555-5555-4555-8555-555555555555",
		Name:            "dell-live-iso",
		Driver:          "idrac-redfish",
		DeployInterface: "ramdisk",
		BootMode:        "uefi",
		DriverInfo:      map[string]any{"redfish_address": "idrac-redfish://10.0.0.55"},
		DriverInternalInfo: map[string]any{},
		InstanceInfo: map[string]any{
			"boot_iso": "https://upstream.local/talos-live.iso",
		},
		ProvisionState: domain.StateAvailable,
		CreatedAt:      time.Now().UTC(),
	}
	if err := st.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}

	// Provision live-iso with JSON configdrive
	err = eng.ChangeProvisionState(ctx, node.UUID, engine.ProvisionRequest{
		Target: domain.VerbActive,
		ConfigDrive: map[string]any{
			"user_data": "#cloud-config\nhostname: dell-live-iso\n",
		},
	})
	if err != nil {
		t.Fatalf("ChangeProvisionState(active): %v", err)
	}
	eng.Wait()

	got, err := st.GetNode(ctx, node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProvisionState != domain.StateActive || got.PowerState != domain.PowerOn {
		t.Fatalf("expected active + power on, got state=%q power=%q err=%v", got.ProvisionState, got.PowerState, got.LastError)
	}

	// Verify both live-iso (cdrom) and configdrive (usb) virtual media were attached
	vms, err := eng.ListVirtualMedia(ctx, node.UUID)
	if err != nil || len(vms) != 2 {
		t.Fatalf("expected 2 attached virtual media devices (cdrom + usb configdrive), got %+v err=%v", vms, err)
	}
	bootCfg, err := eng.GetBootDevice(ctx, node.UUID)
	if err != nil || bootCfg.Device != "cdrom" || !bootCfg.Persistent {
		t.Fatalf("expected persistent cdrom boot, got %+v err=%v", bootCfg, err)
	}

	// Deprovision ejects media, cleans up files, and powers off
	if err := eng.ChangeProvisionState(ctx, node.UUID, engine.ProvisionRequest{Target: domain.VerbDeleted}); err != nil {
		t.Fatalf("ChangeProvisionState(deleted): %v", err)
	}
	eng.Wait()

	vmsAfter, err := eng.ListVirtualMedia(ctx, node.UUID)
	if err != nil || len(vmsAfter) != 0 {
		t.Fatalf("expected virtual media ejected after delete, got %+v err=%v", vmsAfter, err)
	}
	gotAfter, _ := st.GetNode(ctx, node.UUID)
	if gotAfter.ProvisionState != domain.StateAvailable || gotAfter.PowerState != domain.PowerOff {
		t.Fatalf("expected available + power off after delete, got state=%q power=%q", gotAfter.ProvisionState, gotAfter.PowerState)
	}
	if _, ok := gotAfter.DriverInternalInfo["configdrive_url"]; ok && strings.Contains(gotAfter.DriverInternalInfo["configdrive_url"].(string), "configdrive") {
		t.Fatalf("expected configdrive_url cleared after delete")
	}
}
