package workflow_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/oliver-frommel/marto/internal/agent/ipa"
	"github.com/oliver-frommel/marto/internal/bmc/mock"
	"github.com/oliver-frommel/marto/internal/domain"
	"github.com/oliver-frommel/marto/internal/engine"
	"github.com/oliver-frommel/marto/internal/store/postgres"
	"github.com/oliver-frommel/marto/internal/store/sqlite"
	"github.com/oliver-frommel/marto/internal/telemetry"
	"github.com/oliver-frommel/marto/internal/workflow"
)

func waitJobCompleted(t *testing.T, ch <-chan *river.Event) {
	t.Helper()
	select {
	case <-ch:
		return
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for River job to complete")
	}
}

type fakeIPATransport struct{}

func (fakeIPATransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	var body struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(req.Body).Decode(&body)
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

func TestRiverSQLiteProvisioningAndIPAWorflows(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "river-marto.db")

	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer st.Close()

	eng := engine.New(st, mock.New(), telemetry.NewMetrics(), nil)
	eng.SetAgentClient(
		ipa.NewClient(ipa.WithTransport(fakeIPATransport{}), ipa.WithPollInterval(5*time.Millisecond)),
		engine.AgentConfig{
			DefaultIPAISO:    "https://images.local/ipa.iso",
			FastTrack:        true,
			HeartbeatTimeout: 60 * time.Second,
		},
	)

	disp, err := workflow.NewRiverDispatcher(st, eng, workflow.RiverConfig{
		MaxWorkers:        2,
		FetchPollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewRiverDispatcher: %v", err)
	}
	if err := disp.Start(ctx); err != nil {
		t.Fatalf("River Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = disp.Stop(stopCtx)
	}()

	eng.SetDispatcher(disp)

	sub, cancelSub := disp.Client().Subscribe(river.EventKindJobCompleted)
	defer cancelSub()

	// 1. Create a Dell iDRAC node in SQLite
	autoClean := false
	node := &domain.Node{
		UUID:               "12121212-1212-4121-8121-121212121212",
		Name:               "dell-river-01",
		Driver:             "idrac-redfish",
		AutomatedClean:     &autoClean,
		DriverInfo:         map[string]any{"redfish_address": "idrac-redfish://10.0.0.12"},
		DriverInternalInfo: map[string]any{},
		InstanceInfo:       map[string]any{"image_source": "https://images.local/os.raw"},
		ProvisionState:     domain.StateEnroll,
		CreatedAt:          time.Now().UTC(),
	}
	if err := st.CreateNode(ctx, node); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}

	// 2. Drive enroll -> manageable -> available -> wait call-back via durable River jobs
	for _, verb := range []domain.ProvisionVerb{domain.VerbManage, domain.VerbProvide, domain.VerbActive} {
		if err := eng.ChangeProvisionState(ctx, node.UUID, engine.ProvisionRequest{Target: verb}); err != nil {
			t.Fatalf("ChangeProvisionState(%s): %v", verb, err)
		}
		waitJobCompleted(t, sub)
	}

	got, _ := st.GetNode(ctx, node.UUID)
	if got.ProvisionState != domain.StateWaitCallback {
		t.Fatalf("expected wait call-back after River deploy boot, got %s (err=%v)", got.ProvisionState, got.LastError)
	}

	// 3. IPA heartbeat enqueues durable River AgentWorkflow job -> completes to active!
	token, _ := got.DriverInternalInfo["agent_token"].(string)
	if err := eng.HandleHeartbeat(ctx, node.UUID, struct {
		CallbackURL        string `json:"callback_url"`
		AgentToken         string `json:"agent_token"`
		AgentVersion       string `json:"agent_version,omitempty"`
		AgentVerifyCA      string `json:"agent_verify_ca,omitempty"`
		AgentStatus        string `json:"agent_status,omitempty"`
		AgentStatusMessage string `json:"agent_status_message,omitempty"`
	}{
		CallbackURL: "http://10.0.0.12:9999",
		AgentToken:  token,
	}); err != nil {
		t.Fatalf("HandleHeartbeat: %v", err)
	}
	waitJobCompleted(t, sub)

	active, _ := st.GetNode(ctx, node.UUID)
	if active.ProvisionState != domain.StateActive {
		t.Fatalf("expected active after River IPA workflow, got %s (err=%v)", active.ProvisionState, active.LastError)
	}
}

func TestRiverSQLiteDurableJobSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "river-restart.db")

	// Phase A: Open DB, migrate River, enqueue a job WITHOUT starting workers (simulates crash right after enqueue).
	st1, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	eng1 := engine.New(st1, mock.New(), telemetry.NewMetrics(), nil)
	disp1, err := workflow.NewRiverDispatcher(st1, eng1, workflow.RiverConfig{
		MaxWorkers:        2,
		FetchPollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := disp1.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	eng1.SetDispatcher(disp1)

	node := &domain.Node{
		UUID:               "34343434-3434-4343-8343-343434343434",
		Name:               "dell-survives-restart",
		Driver:             "idrac-redfish",
		DriverInfo:         map[string]any{"redfish_address": "idrac-redfish://10.0.0.34"},
		DriverInternalInfo: map[string]any{},
		ProvisionState:     domain.StateEnroll,
		CreatedAt:          time.Now().UTC(),
	}
	if err := st1.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	if err := eng1.ChangeProvisionState(ctx, node.UUID, engine.ProvisionRequest{Target: domain.VerbManage}); err != nil {
		t.Fatalf("ChangeProvisionState(manage): %v", err)
	}
	_ = st1.Close()

	// Phase B: Reopen same SQLite DB in a fresh Engine + RiverDispatcher and start workers.
	st2, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	eng2 := engine.New(st2, mock.New(), telemetry.NewMetrics(), nil)
	disp2, err := workflow.NewRiverDispatcher(st2, eng2, workflow.RiverConfig{
		MaxWorkers:        2,
		FetchPollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	sub, cancelSub := disp2.Client().Subscribe(river.EventKindJobCompleted)
	defer cancelSub()

	if err := disp2.Start(ctx); err != nil {
		t.Fatalf("Start after restart: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = disp2.Stop(stopCtx)
	}()

	// Persisted job executes automatically after restart!
	waitJobCompleted(t, sub)

	got, err := st2.GetNode(ctx, node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProvisionState != domain.StateManageable {
		t.Fatalf("expected persisted River job to move node to manageable after restart, got %s", got.ProvisionState)
	}
}

func TestRiverSQLiteCrossReplicaCancelNode(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "river-cancel.db")

	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	eng1 := engine.New(st, mock.New(), telemetry.NewMetrics(), nil)
	disp1, err := workflow.NewRiverDispatcher(st, eng1, workflow.RiverConfig{
		MaxWorkers:        2,
		FetchPollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := disp1.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	eng1.SetDispatcher(disp1)

	node := &domain.Node{
		UUID:               "78787878-7878-4787-8787-787878787878",
		Name:               "dell-cross-replica-cancel",
		Driver:             "idrac-redfish",
		DriverInfo:         map[string]any{"redfish_address": "idrac-redfish://10.0.0.78"},
		DriverInternalInfo: map[string]any{},
		ProvisionState:     domain.StateEnroll,
		CreatedAt:          time.Now().UTC(),
	}
	if err := st.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	if err := eng1.ChangeProvisionState(ctx, node.UUID, engine.ProvisionRequest{Target: domain.VerbManage}); err != nil {
		t.Fatalf("ChangeProvisionState(manage): %v", err)
	}

	// Simulate a second HA replica with an empty in-memory activeJobs map cancelling the job.
	eng2 := engine.New(st, mock.New(), telemetry.NewMetrics(), nil)
	disp2, err := workflow.NewRiverDispatcher(st, eng2, workflow.RiverConfig{
		MaxWorkers:        2,
		FetchPollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := disp2.CancelNode(ctx, node.UUID); err != nil {
		t.Fatalf("CancelNode on replica 2: %v", err)
	}

	listed, err := disp2.Client().JobList(ctx, river.NewJobListParams().
		Kinds(workflow.ProvisionNodeArgs{}.Kind()).
		States(rivertype.JobStateCancelled).
		First(10))
	if err != nil {
		t.Fatalf("JobList: %v", err)
	}
	if len(listed.Jobs) != 1 {
		t.Fatalf("expected 1 cancelled River job for node, got %d", len(listed.Jobs))
	}
}

func TestRiverPostgresIntegration(t *testing.T) {
	dsn := os.Getenv("MARTO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MARTO_TEST_POSTGRES_DSN not set; skipping live PostgreSQL River integration test")
	}

	ctx := context.Background()
	st, err := postgres.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("postgres.Open: %v", err)
	}
	defer st.Close()

	eng := engine.New(st, mock.New(), telemetry.NewMetrics(), nil)
	disp, err := workflow.NewRiverDispatcher(st, eng, workflow.RiverConfig{
		MaxWorkers:        4,
		FetchPollInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewRiverDispatcher(postgres): %v", err)
	}
	if err := disp.Start(ctx); err != nil {
		t.Fatalf("River Start(postgres): %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = disp.Stop(stopCtx)
	}()
	eng.SetDispatcher(disp)

	sub, cancelSub := disp.Client().Subscribe(river.EventKindJobCompleted)
	defer cancelSub()

	node := &domain.Node{
		UUID:               "56565656-5656-4565-8565-565656565656",
		Name:               "pg-river-dell-01",
		Driver:             "idrac-redfish",
		DriverInfo:         map[string]any{"redfish_address": "idrac-redfish://10.0.0.56"},
		DriverInternalInfo: map[string]any{},
		ProvisionState:     domain.StateEnroll,
		CreatedAt:          time.Now().UTC(),
	}
	_ = st.DeleteNode(ctx, node.UUID)
	if err := st.CreateNode(ctx, node); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	defer func() { _ = st.DeleteNode(ctx, node.UUID) }()

	if err := eng.ChangeProvisionState(ctx, node.UUID, engine.ProvisionRequest{Target: domain.VerbManage}); err != nil {
		t.Fatalf("ChangeProvisionState(manage): %v", err)
	}
	waitJobCompleted(t, sub)

	got, err := st.GetNode(ctx, node.UUID)
	if err != nil {
		t.Fatalf("GetNode: %v", err)
	}
	if got.ProvisionState != domain.StateManageable {
		t.Fatalf("expected manageable after Postgres River job, got %s", got.ProvisionState)
	}
}
