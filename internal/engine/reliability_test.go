package engine_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/bmc/mock"
	"github.com/oliver-frommel/marto/internal/domain"
	"github.com/oliver-frommel/marto/internal/engine"
	"github.com/oliver-frommel/marto/internal/store/memory"
	"github.com/oliver-frommel/marto/internal/telemetry"
)

// blackoutBMC wraps mock.Driver and simulates a temporary iDRAC HTTPS blackout
// during BIOS/firmware reboot job polling.
type blackoutBMC struct {
	*mock.Driver
	failPolls int32
	pollCount atomic.Int32
}

func (b *blackoutBMC) ApplyBIOSSettings(ctx context.Context, ep bmc.Endpoint, settings map[string]any) (*bmc.JobStatus, error) {
	if _, err := b.Driver.ApplyBIOSSettings(ctx, ep, settings); err != nil {
		return nil, err
	}
	return &bmc.JobStatus{
		ID:         "JID_BLACKOUT_1",
		State:      "Scheduled",
		RebootNeed: true,
	}, nil
}

func (b *blackoutBMC) PollJob(_ context.Context, _ bmc.Endpoint, jobID string) (*bmc.JobStatus, error) {
	n := b.pollCount.Add(1)
	if n <= b.failPolls {
		return nil, errors.New("connection reset by peer (iDRAC rebooting)")
	}
	return &bmc.JobStatus{ID: jobID, State: "Completed", Percent: 100}, nil
}

func TestWaitForBMCJobSurvivesTransientRebootBlackout(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	drv := &blackoutBMC{Driver: mock.New(), failPolls: 4}
	eng := engine.New(st, drv, telemetry.NewMetrics(), nil)
	eng.SetJobPollInterval(5 * time.Millisecond)
	eng.SetMaxPollErrors(6)

	node := &domain.Node{
		UUID:           "node-blackout-1",
		Driver:         "idrac-redfish",
		DriverInfo:     map[string]any{"redfish_address": "https://10.0.0.99"},
		ProvisionState: domain.StateManageable,
		CreatedAt:      time.Now().UTC(),
	}
	if err := st.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}

	err := eng.ChangeProvisionState(ctx, node.UUID, engine.ProvisionRequest{
		Target: domain.VerbClean,
		CleanSteps: []domain.Step{
			{
				Interface: "bios",
				Step:      "apply_configuration",
				Args: map[string]any{
					"settings": []any{
						map[string]any{"name": "BootMode", "value": "Uefi"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("ChangeProvisionState(clean): %v", err)
	}
	eng.Wait()

	got, err := st.GetNode(ctx, node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProvisionState != domain.StateManageable {
		t.Fatalf("expected manageable after surviving reboot blackout, got %s (err=%v)", got.ProvisionState, got.LastError)
	}
	if drv.pollCount.Load() != 5 {
		t.Fatalf("expected 5 PollJob calls (4 transient errors + 1 completion), got %d", drv.pollCount.Load())
	}
}

func TestRunProvisionTaskIdempotencyAndClearStaleInFlight(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	eng := engine.New(st, mock.New(), telemetry.NewMetrics(), nil)

	// Node already transitioned to manageable (e.g. River retry after previous attempt finished).
	node := &domain.Node{
		UUID:           "node-idem-1",
		Driver:         "redfish",
		DriverInfo:     map[string]any{"redfish_address": "https://10.0.0.100"},
		ProvisionState: domain.StateManageable,
		CreatedAt:      time.Now().UTC(),
	}
	if err := st.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	// Stale transition expecting StateVerifying must be a no-op.
	eng.RunProvisionTask(ctx, node.UUID, domain.VerbManage, domain.Transition{
		NextState:   domain.StateVerifying,
		TargetState: domain.StateManageable,
	})
	got, _ := st.GetNode(ctx, node.UUID)
	if got.ProvisionState != domain.StateManageable {
		t.Fatalf("expected node state unchanged (manageable), got %s", got.ProvisionState)
	}

	// Node in wait state with stale agent_work_in_flight flag is cleared on startup.
	waitNode := &domain.Node{
		UUID:               "node-wait-1",
		Driver:             "redfish",
		DriverInfo:         map[string]any{"redfish_address": "https://10.0.0.101"},
		DriverInternalInfo: map[string]any{"agent_work_in_flight": true},
		ProvisionState:     domain.StateWaitCallback,
		CreatedAt:          time.Now().UTC(),
	}
	if err := st.CreateNode(ctx, waitNode); err != nil {
		t.Fatal(err)
	}
	if err := eng.ClearStaleInFlight(ctx); err != nil {
		t.Fatalf("ClearStaleInFlight: %v", err)
	}
	reloaded, _ := st.GetNode(ctx, waitNode.UUID)
	if _, exists := reloaded.DriverInternalInfo["agent_work_in_flight"]; exists {
		t.Fatalf("expected stale agent_work_in_flight cleared")
	}
}
