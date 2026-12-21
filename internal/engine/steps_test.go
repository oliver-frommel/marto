package engine_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sarcastic-metal/sarcastic/internal/bmc"
	"github.com/sarcastic-metal/sarcastic/internal/bmc/mock"
	"github.com/sarcastic-metal/sarcastic/internal/domain"
	"github.com/sarcastic-metal/sarcastic/internal/engine"
	"github.com/sarcastic-metal/sarcastic/internal/media"
	"github.com/sarcastic-metal/sarcastic/internal/store/memory"
	"github.com/sarcastic-metal/sarcastic/internal/telemetry"
)

type lyingBIOSDriver struct {
	*mock.Driver
}

func (l lyingBIOSDriver) ApplyBIOSSettings(_ context.Context, _ bmc.Endpoint, _ map[string]any) (*bmc.JobStatus, error) {
	// Pretends BIOS LC job succeeded without actually changing any attribute!
	return &bmc.JobStatus{ID: "JID_LIAR", State: "Completed", Percent: 100}, nil
}

func TestOutOfBandBIOSFirmwareRAIDCleanAndServiceSteps(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	drv := mock.New()
	mediaMgr, err := media.NewManager(media.Config{
		RootDir:    t.TempDir(),
		BaseURL:    "https://sarcastic.local/media",
		HTTPClient: &http.Client{Transport: staticRoundTripper{body: []byte("DELL-DUP-BINARY")}},
	})
	if err != nil {
		t.Fatal(err)
	}

	eng := engine.New(st, drv, telemetry.NewMetrics(), nil)
	eng.SetMediaService(mediaMgr)
	eng.SetJobPollInterval(5 * time.Millisecond)

	node := &domain.Node{
		UUID:               "66666666-6666-4666-8666-666666666666",
		Name:               "dell-r650-hw",
		Driver:             "idrac-redfish",
		DriverInfo:         map[string]any{"redfish_address": "idrac-redfish://10.0.0.66"},
		DriverInternalInfo: map[string]any{},
		ProvisionState:     domain.StateManageable,
		TargetRAIDConfig: map[string]any{
			"logical_disks": []any{map[string]any{"size_gb": "MAX", "raid_level": "1"}},
		},
		CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}

	// 1. Run BIOS apply_configuration + Firmware update + RAID create_configuration as manual clean_steps
	err = eng.ChangeProvisionState(ctx, node.UUID, engine.ProvisionRequest{
		Target: domain.VerbClean,
		CleanSteps: []domain.Step{
			{
				Interface: "bios",
				Step:      "apply_configuration",
				Args: map[string]any{
					"settings": []any{
						map[string]any{"name": "ProcVirtualization", "value": "Disabled"},
					},
				},
			},
			{
				Interface: "firmware",
				Step:      "update",
				Args: map[string]any{
					"settings": []any{
						map[string]any{"component": "bios", "url": "https://downloads.dell.local/BIOS_2.19.0.EXE"},
					},
				},
			},
			{
				Interface: "raid",
				Step:      "create_configuration",
			},
		},
	})
	if err != nil {
		t.Fatalf("ChangeProvisionState(clean OOB): %v", err)
	}
	eng.Wait()

	got, err := st.GetNode(ctx, node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProvisionState != domain.StateManageable || got.LastError != nil {
		t.Fatalf("expected manageable with no error, got state=%q err=%v", got.ProvisionState, got.LastError)
	}
	if len(got.RAIDConfig) == 0 {
		t.Fatalf("expected raid_config populated after raid.create_configuration")
	}

	biosSettings, err := st.GetBIOSSettings(ctx, node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	foundUpdated := false
	for _, s := range biosSettings {
		if s.Name == "ProcVirtualization" && s.Value == "Disabled" {
			foundUpdated = true
		}
	}
	if !foundUpdated {
		t.Fatalf("expected ProcVirtualization=Disabled in persisted BIOS settings, got %+v", biosSettings)
	}

	// 2. Transition to active, then run servicing (HostFirmwareSettings online/reboot update)
	for _, verb := range []domain.ProvisionVerb{domain.VerbProvide, domain.VerbActive} {
		if err := eng.ChangeProvisionState(ctx, node.UUID, engine.ProvisionRequest{Target: verb}); err != nil {
			t.Fatalf("ChangeProvisionState(%s): %v", verb, err)
		}
		eng.Wait()
	}

	err = eng.ChangeProvisionState(ctx, node.UUID, engine.ProvisionRequest{
		Target: domain.VerbService,
		ServiceSteps: []domain.Step{
			{
				Interface: "bios",
				Step:      "apply_configuration",
				Args: map[string]any{
					"settings": []any{
						map[string]any{"name": "ProcVirtualization", "value": "Enabled"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("ChangeProvisionState(service): %v", err)
	}
	eng.Wait()

	gotAfterService, _ := st.GetNode(ctx, node.UUID)
	if gotAfterService.ProvisionState != domain.StateActive {
		t.Fatalf("expected active after servicing, got %s (err=%v)", gotAfterService.ProvisionState, gotAfterService.LastError)
	}
}

func TestRecoverOnStartupHandlesInterruptedAndWaitStates(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	eng := engine.New(st, mock.New(), telemetry.NewMetrics(), nil)

	// Node 1 was mid-deploying when sarcastic crashed -> must recover to deploy failed
	_ = st.CreateNode(ctx, &domain.Node{
		UUID:               "77777777-7777-4777-8777-777777777777",
		Driver:             "idrac-redfish",
		ProvisionState:     domain.StateDeploying,
		DriverInternalInfo: map[string]any{},
		CreatedAt:          time.Now().UTC(),
	})
	// Node 2 was in wait call-back with stale agent_work_in_flight -> stays in wait call-back, clears guard
	_ = st.CreateNode(ctx, &domain.Node{
		UUID:               "88888888-8888-4888-8888-888888888888",
		Driver:             "idrac-redfish",
		ProvisionState:     domain.StateWaitCallback,
		DriverInternalInfo: map[string]any{"agent_work_in_flight": true},
		CreatedAt:          time.Now().UTC(),
	})

	if err := eng.RecoverOnStartup(ctx); err != nil {
		t.Fatalf("RecoverOnStartup: %v", err)
	}

	n1, _ := st.GetNode(ctx, "77777777-7777-4777-8777-777777777777")
	if n1.ProvisionState != domain.StateDeployFailed || n1.LastError == nil {
		t.Fatalf("expected deploy failed with last_error, got state=%q err=%v", n1.ProvisionState, n1.LastError)
	}
	n2, _ := st.GetNode(ctx, "88888888-8888-4888-8888-888888888888")
	if n2.ProvisionState != domain.StateWaitCallback {
		t.Fatalf("expected wait call-back preserved, got %q", n2.ProvisionState)
	}
	if _, stillSet := n2.DriverInternalInfo["agent_work_in_flight"]; stillSet {
		t.Fatalf("expected stale agent_work_in_flight cleared on recovery")
	}
}

func TestBIOSApplyVerificationCatchesLyingBMC(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	eng := engine.New(st, lyingBIOSDriver{Driver: mock.New()}, telemetry.NewMetrics(), nil)

	node := &domain.Node{
		UUID:               "99999999-9999-4999-8999-999999999999",
		Driver:             "idrac-redfish",
		DriverInfo:         map[string]any{"redfish_address": "idrac-redfish://10.0.0.99"},
		DriverInternalInfo: map[string]any{},
		ProvisionState:     domain.StateManageable,
		CreatedAt:          time.Now().UTC(),
	}
	_ = st.CreateNode(ctx, node)

	err := eng.ChangeProvisionState(ctx, node.UUID, engine.ProvisionRequest{
		Target: domain.VerbClean,
		CleanSteps: []domain.Step{
			{
				Interface: "bios",
				Step:      "apply_configuration",
				Args: map[string]any{
					"settings": []any{
						map[string]any{"name": "ProcVirtualization", "value": "Disabled"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("ChangeProvisionState: %v", err)
	}
	eng.Wait()

	got, _ := st.GetNode(ctx, node.UUID)
	if got.ProvisionState != domain.StateCleanFailed || got.LastError == nil || !strings.Contains(*got.LastError, "ProcVirtualization") {
		t.Fatalf("expected clean failed naming ProcVirtualization mismatch, got state=%q err=%v", got.ProvisionState, got.LastError)
	}
}
