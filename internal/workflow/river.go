package workflow

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/riverdriver/riversqlite"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"

	"github.com/oliver-frommel/marto/internal/domain"
	"github.com/oliver-frommel/marto/internal/engine"
	"github.com/oliver-frommel/marto/internal/store"
)

// nodeJobTag formats a node UUID into a valid River tag matching \A[\w][\w\-]+[\w]\z.
func nodeJobTag(nodeUUID string) string {
	var b strings.Builder
	b.WriteString("node_")
	for i := 0; i < len(nodeUUID); i++ {
		c := nodeUUID[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	tag := b.String()
	if len(tag) > 250 {
		tag = tag[:250]
	}
	if strings.HasSuffix(tag, "-") {
		tag += "0"
	}
	return tag
}

func nodeJobTags(nodeUUID string) []string {
	if nodeUUID == "" {
		return nil
	}
	return []string{nodeJobTag(nodeUUID)}
}

// ProvisionNodeArgs is the persisted River job payload for a node FSM transition.
type ProvisionNodeArgs struct {
	NodeUUID    string                `json:"node_uuid"`
	Verb        domain.ProvisionVerb  `json:"verb"`
	NextState   domain.ProvisionState `json:"next_state"`
	TargetState domain.ProvisionState `json:"target_state"`
}

func (ProvisionNodeArgs) Kind() string { return "marto.provision_node" }

func (a ProvisionNodeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		MaxAttempts: 3,
		Tags:        nodeJobTags(a.NodeUUID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:   true,
			ByPeriod: 5 * time.Minute,
		},
	}
}

// AgentWorkflowArgs is the persisted River job payload triggered on IPA heartbeats.
type AgentWorkflowArgs struct {
	NodeUUID      string                `json:"node_uuid"`
	ExpectedState domain.ProvisionState `json:"expected_state"`
}

func (AgentWorkflowArgs) Kind() string { return "marto.agent_workflow" }

func (a AgentWorkflowArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		MaxAttempts: 3,
		Tags:        nodeJobTags(a.NodeUUID),
		UniqueOpts: river.UniqueOpts{
			ByArgs:   true,
			ByPeriod: 5 * time.Minute,
		},
	}
}

// PowerSyncArgs is a periodic River job syncing out-of-band BMC power/health
// and running heartbeat timeout watchdogs.
type PowerSyncArgs struct{}

func (PowerSyncArgs) Kind() string { return "marto.power_sync" }

type provisionNodeWorker struct {
	river.WorkerDefaults[ProvisionNodeArgs]
	eng *engine.Engine
}

func (w *provisionNodeWorker) Timeout(_ *river.Job[ProvisionNodeArgs]) time.Duration {
	return 30 * time.Minute
}

func (w *provisionNodeWorker) Work(ctx context.Context, job *river.Job[ProvisionNodeArgs]) error {
	a := job.Args
	w.eng.RunProvisionTask(ctx, a.NodeUUID, a.Verb, domain.Transition{
		NextState:   a.NextState,
		TargetState: a.TargetState,
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

type agentWorkflowWorker struct {
	river.WorkerDefaults[AgentWorkflowArgs]
	eng *engine.Engine
}

func (w *agentWorkflowWorker) Timeout(_ *river.Job[AgentWorkflowArgs]) time.Duration {
	return 30 * time.Minute
}

func (w *agentWorkflowWorker) Work(ctx context.Context, job *river.Job[AgentWorkflowArgs]) error {
	a := job.Args
	w.eng.RunAgentWorkflow(ctx, a.NodeUUID, a.ExpectedState)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

type powerSyncWorker struct {
	river.WorkerDefaults[PowerSyncArgs]
	eng *engine.Engine
}

func (w *powerSyncWorker) Work(ctx context.Context, _ *river.Job[PowerSyncArgs]) error {
	w.eng.SyncAllNodes(ctx)
	w.eng.CheckHeartbeatTimeouts(ctx)
	return nil
}

// RiverConfig configures the swappable River durable workflow engine.
type RiverConfig struct {
	MaxWorkers        int
	FetchPollInterval time.Duration
	PowerSyncInterval time.Duration
	Logger            *slog.Logger
}

// RiverDispatcher implements engine.Dispatcher on top of River with swappable
// SQLite (riversqlite) and PostgreSQL (riverdatabasesql) drivers sharing *sql.Tx.
type RiverDispatcher struct {
	driver riverdriver.Driver[*sql.Tx]
	client *river.Client[*sql.Tx]
	logger *slog.Logger

	mu         sync.Mutex
	activeJobs map[string]int64
}

// NewRiverDispatcher constructs a durable River workflow dispatcher backed by
// either SQLite or PostgreSQL based on st.Dialect().
func NewRiverDispatcher(st store.SQLBacked, eng *engine.Engine, cfg RiverConfig) (*RiverDispatcher, error) {
	var drv riverdriver.Driver[*sql.Tx]
	switch st.Dialect() {
	case store.DialectSQLite:
		drv = riversqlite.New(st.DB())
	case store.DialectPostgres:
		drv = riverdatabasesql.New(st.DB())
	default:
		return nil, fmt.Errorf("unsupported SQL dialect %q for River", st.Dialect())
	}

	if cfg.MaxWorkers <= 0 {
		if st.Dialect() == store.DialectSQLite {
			cfg.MaxWorkers = 4
		} else {
			cfg.MaxWorkers = 32
		}
	}
	if cfg.FetchPollInterval <= 0 {
		cfg.FetchPollInterval = 250 * time.Millisecond
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	workers := river.NewWorkers()
	river.AddWorker(workers, &provisionNodeWorker{eng: eng})
	river.AddWorker(workers, &agentWorkflowWorker{eng: eng})
	river.AddWorker(workers, &powerSyncWorker{eng: eng})

	var periodicJobs []*river.PeriodicJob
	if cfg.PowerSyncInterval > 0 {
		periodicJobs = append(periodicJobs, river.NewPeriodicJob(
			river.PeriodicInterval(cfg.PowerSyncInterval),
			func() (river.JobArgs, *river.InsertOpts) {
				return PowerSyncArgs{}, &river.InsertOpts{MaxAttempts: 1}
			},
			&river.PeriodicJobOpts{RunOnStart: false},
		))
	}

	fetchCooldown := 100 * time.Millisecond
	if cfg.FetchPollInterval < fetchCooldown {
		fetchCooldown = cfg.FetchPollInterval
	}

	client, err := river.NewClient(drv, &river.Config{
		Logger:            cfg.Logger,
		FetchCooldown:     fetchCooldown,
		FetchPollInterval: cfg.FetchPollInterval,
		JobTimeout:        30 * time.Minute,
		Queues: map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: cfg.MaxWorkers},
		},
		PeriodicJobs: periodicJobs,
		Workers:      workers,
	})
	if err != nil {
		return nil, fmt.Errorf("create river client (%s): %w", st.Dialect(), err)
	}

	return &RiverDispatcher{
		driver:     drv,
		client:     client,
		logger:     cfg.Logger,
		activeJobs: make(map[string]int64),
	}, nil
}

// Migrate applies River's internal SQLite or PostgreSQL schema migrations idempotently.
func (d *RiverDispatcher) Migrate(ctx context.Context) error {
	migrator, err := rivermigrate.New(d.driver, nil)
	if err != nil {
		return fmt.Errorf("init river migrator: %w", err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("migrate river schema: %w", err)
	}
	return nil
}

// Start runs schema migrations and starts River's background workers.
func (d *RiverDispatcher) Start(ctx context.Context) error {
	if err := d.Migrate(ctx); err != nil {
		return err
	}
	return d.client.Start(ctx)
}

// Stop gracefully drains in-flight River jobs.
func (d *RiverDispatcher) Stop(ctx context.Context) error {
	return d.client.Stop(ctx)
}

// Client exposes the underlying *river.Client[*sql.Tx] (e.g. for test subscriptions).
func (d *RiverDispatcher) Client() *river.Client[*sql.Tx] {
	return d.client
}

func (d *RiverDispatcher) EnqueueProvision(ctx context.Context, task engine.ProvisionTask) error {
	res, err := d.client.Insert(ctx, ProvisionNodeArgs{
		NodeUUID:    task.NodeUUID,
		Verb:        task.Verb,
		NextState:   task.NextState,
		TargetState: task.TargetState,
	}, nil)
	if err != nil {
		return fmt.Errorf("enqueue river provision job: %w", err)
	}
	d.mu.Lock()
	d.activeJobs[task.NodeUUID] = res.Job.ID
	d.mu.Unlock()
	return nil
}

func (d *RiverDispatcher) EnqueueAgentWorkflow(ctx context.Context, task engine.AgentWorkflowTask) error {
	res, err := d.client.Insert(ctx, AgentWorkflowArgs{
		NodeUUID:      task.NodeUUID,
		ExpectedState: task.ExpectedState,
	}, nil)
	if err != nil {
		return fmt.Errorf("enqueue river agent workflow job: %w", err)
	}
	d.mu.Lock()
	d.activeJobs[task.NodeUUID] = res.Job.ID
	d.mu.Unlock()
	return nil
}

func (d *RiverDispatcher) CancelNode(ctx context.Context, nodeUUID string) error {
	d.mu.Lock()
	localJobID, hasLocal := d.activeJobs[nodeUUID]
	delete(d.activeJobs, nodeUUID)
	d.mu.Unlock()

	cancelled := make(map[int64]bool)
	var firstErr error
	if hasLocal && localJobID > 0 {
		cancelled[localJobID] = true
		if _, err := d.client.JobCancel(ctx, localJobID); err != nil {
			firstErr = err
		}
	}

	// Cross-replica / post-restart cancellation: query River's own job table by
	// node tag so any replica can cancel active jobs without touching the nodes table.
	if nodeUUID != "" {
		params := river.NewJobListParams().
			Kinds(ProvisionNodeArgs{}.Kind(), AgentWorkflowArgs{}.Kind()).
			States(
				rivertype.JobStateAvailable,
				rivertype.JobStateRunning,
				rivertype.JobStateRetryable,
				rivertype.JobStateScheduled,
			).
			TagsAny(nodeJobTag(nodeUUID)).
			First(50)
		if res, err := d.client.JobList(ctx, params); err == nil {
			for _, j := range res.Jobs {
				if cancelled[j.ID] {
					continue
				}
				cancelled[j.ID] = true
				if _, err := d.client.JobCancel(ctx, j.ID); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		} else if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
