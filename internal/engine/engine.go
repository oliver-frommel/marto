package engine

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/oliver-frommel/marto/internal/agent"
	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/domain"
	"github.com/oliver-frommel/marto/internal/media"
	"github.com/oliver-frommel/marto/internal/store"
	"github.com/oliver-frommel/marto/internal/telemetry"
)

// ProvisionRequest captures the payload of PUT /v1/nodes/{id}/states/provision.
type ProvisionRequest struct {
	Target       domain.ProvisionVerb `json:"target"`
	ConfigDrive  any                  `json:"configdrive,omitempty"`
	CleanSteps   []domain.Step        `json:"clean_steps,omitempty"`
	DeploySteps  []domain.Step        `json:"deploy_steps,omitempty"`
	ServiceSteps []domain.Step        `json:"service_steps,omitempty"`
}

type refMutex struct {
	mu   sync.Mutex
	refs int
}

// Engine owns node lifecycle orchestration, per-node locking, async provision
// transitions, and periodic power/health synchronization.
type Engine struct {
	store           store.Store
	driver          bmc.Driver
	media           media.Service
	agent           agent.Client
	agentCfg        AgentConfig
	dispatcher      Dispatcher
	deploySem       chan struct{}
	jobPollInterval time.Duration
	jobTimeout      time.Duration
	maxPollErrors   int
	metrics         *telemetry.Metrics
	logger          *slog.Logger

	locksMu   sync.Mutex
	nodeLocks map[string]*refMutex

	tasksMu     sync.Mutex
	activeTasks map[string]context.CancelFunc
	wg          sync.WaitGroup
}

// SetDispatcher attaches a durable workflow dispatcher (e.g., River on SQLite/Postgres).
func (e *Engine) SetDispatcher(d Dispatcher) {
	e.dispatcher = d
}

// SetMaxConcurrentDeploys bounds simultaneous OS/ISO deployments per replica to
// protect rack uplinks and image servers during large fleet rollouts.
func (e *Engine) SetMaxConcurrentDeploys(limit int) {
	if limit > 0 {
		e.deploySem = make(chan struct{}, limit)
	} else {
		e.deploySem = nil
	}
}

// SetJobPollInterval configures how frequently Redfish/iDRAC async jobs are polled.
func (e *Engine) SetJobPollInterval(d time.Duration) {
	e.jobPollInterval = d
}

// SetJobTimeout configures the maximum duration waitForBMCJob waits for an async BMC job.
func (e *Engine) SetJobTimeout(d time.Duration) {
	e.jobTimeout = d
}

// SetMaxPollErrors configures how many consecutive transient PollJob errors are tolerated
// (e.g. during an iDRAC reboot blackout) before failing the BMC job.
func (e *Engine) SetMaxPollErrors(n int) {
	e.maxPollErrors = n
}

func New(st store.Store, drv bmc.Driver, metrics *telemetry.Metrics, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		store:       st,
		driver:      drv,
		metrics:     metrics,
		logger:      logger,
		nodeLocks:   make(map[string]*refMutex),
		activeTasks: make(map[string]context.CancelFunc),
	}
}

// SetMediaService attaches the virtual media & image cache service to the engine.
func (e *Engine) SetMediaService(m media.Service) {
	e.media = m
}

func (e *Engine) lockNode(uuid string) func() {
	e.locksMu.Lock()
	entry, ok := e.nodeLocks[uuid]
	if !ok {
		entry = &refMutex{}
		e.nodeLocks[uuid] = entry
	}
	entry.refs++
	e.locksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		e.locksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(e.nodeLocks, uuid)
		}
		e.locksMu.Unlock()
	}
}

// Wait drains any in-flight asynchronous node tasks (used on graceful shutdown & tests).
func (e *Engine) Wait() {
	e.wg.Wait()
}

// EndpointFromNode extracts Redfish connection parameters from node.driver_info.
func EndpointFromNode(node *domain.Node) bmc.Endpoint {
	str := func(key string) string {
		if v, ok := node.DriverInfo[key].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	verifyCA := true
	switch v := node.DriverInfo["redfish_verify_ca"].(type) {
	case bool:
		verifyCA = v
	case string:
		lower := strings.ToLower(strings.TrimSpace(v))
		if lower == "false" || lower == "0" || lower == "no" {
			verifyCA = false
		}
	}
	ep := bmc.Endpoint{
		Address:    str("redfish_address"),
		SystemID:   str("redfish_system_id"),
		Username:   str("redfish_username"),
		Password:   str("redfish_password"),
		VerifyCA:   verifyCA,
		CACertPath: str("redfish_verify_ca_path"),
		VendorHint: node.Driver,
	}
	return ep
}

// ValidateNode validates BMC connectivity and driver_info for GET /v1/nodes/{id}/validate.
func (e *Engine) ValidateNode(ctx context.Context, ident string) (map[string]domain.ValidationResult, error) {
	node, err := e.store.GetNode(ctx, ident)
	if err != nil {
		return nil, err
	}
	ep := EndpointFromNode(node)
	err = e.driver.Validate(ctx, ep)
	e.metrics.ObserveBMCCall("validate", err)

	bmcRes := domain.ValidationResult{Result: err == nil}
	if err != nil {
		bmcRes.Reason = err.Error()
	}
	return map[string]domain.ValidationResult{
		"power":      bmcRes,
		"management": bmcRes,
		"boot":       bmcRes,
		"deploy":     {Result: true},
		"inspect":    bmcRes,
		"bios":       bmcRes,
		"firmware":   bmcRes,
		"raid":       bmcRes,
	}, nil
}

// SetPowerState executes an out-of-band power change, respecting disable_power_off (1.95).
func (e *Engine) SetPowerState(ctx context.Context, ident, target string) error {
	node, err := e.store.GetNode(ctx, ident)
	if err != nil {
		return err
	}
	unlock := e.lockNode(node.UUID)
	defer unlock()

	// Re-fetch under lock
	node, err = e.store.GetNode(ctx, node.UUID)
	if err != nil {
		return err
	}

	if node.DisablePowerOff && (target == "power off" || target == "soft power off") {
		return domain.BadRequest("power off is disabled for node %s (disable_power_off=true)", node.UUID)
	}

	ep := EndpointFromNode(node)
	if err := e.driver.SetPowerState(ctx, ep, target); err != nil {
		e.metrics.ObserveBMCCall("set_power_state", err)
		msg := err.Error()
		node.LastError = &msg
		_ = e.store.UpdateNode(ctx, node)
		return err
	}
	e.metrics.ObserveBMCCall("set_power_state", nil)

	ps, err := e.driver.GetPowerState(ctx, ep)
	e.metrics.ObserveBMCCall("get_power_state", err)
	if err == nil {
		node.PowerState = ps
	}
	node.TargetPowerState = ""
	node.LastError = nil
	now := time.Now().UTC()
	node.UpdatedAt = &now
	return e.store.UpdateNode(ctx, node)
}

// ChangeProvisionState validates and initiates an async Ironic FSM transition.
func (e *Engine) ChangeProvisionState(ctx context.Context, ident string, req ProvisionRequest) error {
	node, err := e.store.GetNode(ctx, ident)
	if err != nil {
		return err
	}
	unlock := e.lockNode(node.UUID)
	defer unlock()

	node, err = e.store.GetNode(ctx, node.UUID)
	if err != nil {
		return err
	}

	if req.Target == domain.VerbClean && len(req.CleanSteps) == 0 {
		return domain.BadRequest("clean_steps is required for manual cleaning")
	}
	if req.Target == domain.VerbService && len(req.ServiceSteps) == 0 {
		return domain.BadRequest("service_steps is required for servicing")
	}

	tr, err := domain.NextProvisionTransition(node.ProvisionState, req.Target)
	if err != nil {
		return err
	}

	from := node.ProvisionState
	now := time.Now().UTC()
	node.ProvisionState = tr.NextState
	node.TargetProvisionState = tr.TargetState
	node.LastError = nil
	node.UpdatedAt = &now
	node.ProvisionUpdatedAt = &now

	if node.DriverInternalInfo == nil {
		node.DriverInternalInfo = map[string]any{}
	}
	if hasConfigDrive(req.ConfigDrive) {
		node.DriverInternalInfo["configdrive_present"] = true
		if e.media != nil {
			cdInput, err := media.ParseConfigDrive(req.ConfigDrive)
			if err != nil {
				return domain.BadRequest("invalid configdrive: %v", err)
			}
			cdURL, err := e.media.BuildConfigDriveISO(ctx, node.UUID, cdInput)
			if err != nil {
				return fmt.Errorf("build configdrive ISO: %w", err)
			}
			node.DriverInternalInfo["configdrive_url"] = cdURL
		}
	}
	if len(req.CleanSteps) > 0 {
		node.DriverInternalInfo["clean_steps"] = req.CleanSteps
	}
	if len(req.DeploySteps) > 0 {
		node.DriverInternalInfo["deploy_steps"] = req.DeploySteps
	}
	if len(req.ServiceSteps) > 0 {
		node.DriverInternalInfo["service_steps"] = req.ServiceSteps
	}

	if err := e.store.UpdateNode(ctx, node); err != nil {
		return err
	}
	e.metrics.IncTransition(string(from), string(req.Target), string(tr.NextState))
	e.logger.Info("provision state transition accepted",
		"node_uuid", node.UUID,
		"transition", domain.FormatStateTransition(from, req.Target, tr),
	)

	// Abort cancels any active background task (or durable River job) immediately.
	if req.Target == domain.VerbAbort {
		e.cancelActiveTask(node.UUID)
		if e.dispatcher != nil {
			_ = e.dispatcher.CancelNode(ctx, node.UUID)
		}
		return nil
	}

	// If transition is already a terminal/stable state (e.g., clean failed -> manageable), we're done.
	if tr.TargetState == "" {
		return nil
	}

	if e.dispatcher != nil {
		return e.dispatcher.EnqueueProvision(ctx, ProvisionTask{
			NodeUUID:    node.UUID,
			Verb:        req.Target,
			NextState:   tr.NextState,
			TargetState: tr.TargetState,
		})
	}

	// Fallback in-process asynchronous worker when no durable dispatcher is configured.
	taskCtx, cancel := context.WithCancel(context.Background())
	e.registerActiveTask(node.UUID, cancel)
	nodeUUID := node.UUID
	verb := req.Target

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer e.clearActiveTask(nodeUUID, cancel)
		e.RunProvisionTask(taskCtx, nodeUUID, verb, tr)
	}()

	return nil
}

func (e *Engine) registerActiveTask(uuid string, cancel context.CancelFunc) {
	e.tasksMu.Lock()
	if prev, ok := e.activeTasks[uuid]; ok {
		prev()
	}
	e.activeTasks[uuid] = cancel
	e.tasksMu.Unlock()
}

func (e *Engine) cancelActiveTask(uuid string) {
	e.tasksMu.Lock()
	if cancel, ok := e.activeTasks[uuid]; ok {
		cancel()
		delete(e.activeTasks, uuid)
	}
	e.tasksMu.Unlock()
}

func (e *Engine) clearActiveTask(uuid string, cancel context.CancelFunc) {
	cancel()
	e.tasksMu.Lock()
	delete(e.activeTasks, uuid)
	e.tasksMu.Unlock()
}

// RunProvisionTask executes a single provisioning transition (invoked by River
// workers or the in-process goroutine fallback).
func (e *Engine) RunProvisionTask(ctx context.Context, nodeUUID string, verb domain.ProvisionVerb, tr domain.Transition) {
	unlock := e.lockNode(nodeUUID)
	defer unlock()

	node, err := e.store.GetNode(ctx, nodeUUID)
	if err != nil {
		return
	}
	if ctx.Err() != nil {
		return
	}
	// Idempotency guard for River retries: skip if the node already moved past NextState
	// (e.g. completed by a previous attempt or aborted via VerbAbort).
	if tr.NextState != "" && node.ProvisionState != tr.NextState {
		return
	}
	if node.DriverInternalInfo == nil {
		node.DriverInternalInfo = map[string]any{}
	}

	ep := EndpointFromNode(node)
	var (
		taskErr   error
		waitState domain.ProvisionState
	)

	switch verb {
	case domain.VerbManage:
		// Verify BMC credentials, sync power, health, BIOS & firmware inventory.
		taskErr = e.driver.Validate(ctx, ep)
		e.metrics.ObserveBMCCall("verify", taskErr)
		if taskErr == nil {
			if ps, err := e.driver.GetPowerState(ctx, ep); err == nil {
				node.PowerState = ps
			}
			if h, err := e.driver.GetHealth(ctx, ep); err == nil {
				node.Health = h
			}
			if bios, err := e.driver.GetBIOSSettings(ctx, ep); err == nil {
				_ = e.store.SaveBIOSSettings(ctx, node.UUID, bios)
			}
			if fw, err := e.driver.GetFirmwareComponents(ctx, ep); err == nil {
				_ = e.store.SaveFirmwareComponents(ctx, node.UUID, fw)
			}
		}

	case domain.VerbInspect:
		now := time.Now().UTC()
		node.InspectionStartedAt = &now
		if useOutOfBandInspect(node, e.agent != nil) {
			taskErr = e.inspectNodeOutOfBand(ctx, node, ep)
		} else {
			taskErr = e.bootIPARamdisk(ctx, node, ep)
			if taskErr == nil {
				waitState = domain.StateInspectWait
			}
		}

	case domain.VerbProvide, domain.VerbClean:
		steps := extractStoredSteps(node.DriverInternalInfo["clean_steps"])
		oobSteps, inBandSteps := partitionSteps(steps)
		if len(oobSteps) > 0 {
			taskErr = e.executeOutOfBandSteps(ctx, node, ep, oobSteps)
		}
		if taskErr == nil {
			skipAutoClean := verb == domain.VerbProvide && node.AutomatedClean != nil && !*node.AutomatedClean
			needIPA := len(inBandSteps) > 0 || (verb == domain.VerbProvide && !skipAutoClean && len(oobSteps) == 0)
			if needIPA && e.agent != nil {
				if len(inBandSteps) > 0 {
					node.DriverInternalInfo["clean_steps"] = inBandSteps
				}
				taskErr = e.bootIPARamdisk(ctx, node, ep)
				if taskErr == nil {
					waitState = domain.StateCleanWait
				}
			} else {
				node.CleanStep = map[string]any{}
				delete(node.DriverInternalInfo, "clean_steps")
			}
		}

	case domain.VerbActive:
		bootISO, _ := node.InstanceInfo["boot_iso"].(string)
		imageSource, _ := node.InstanceInfo["image_source"].(string)
		isLiveISO := node.DeployInterface == "ramdisk" || bootISO != ""
		if !isLiveISO && e.agent != nil && imageSource != "" {
			taskErr = e.bootIPARamdisk(ctx, node, ep)
			if taskErr == nil {
				waitState = domain.StateWaitCallback
			}
		} else {
			taskErr = e.deployNode(ctx, node, ep)
		}

	case domain.VerbDeleted:
		_ = e.driver.DetachVirtualMedia(ctx, ep, "")
		if e.media != nil {
			_ = e.media.CleanupNodeMedia(ctx, node.UUID)
		}
		if !node.DisablePowerOff {
			taskErr = e.driver.SetPowerState(ctx, ep, "power off")
			e.metrics.ObserveBMCCall("delete_power_off", taskErr)
			if taskErr == nil {
				node.PowerState = domain.PowerOff
			}
		}
		node.InstanceUUID = nil
		node.InstanceInfo = map[string]any{}
		delete(node.DriverInternalInfo, "configdrive_url")
		delete(node.DriverInternalInfo, "configdrive_present")
		delete(node.DriverInternalInfo, "agent_token")
		delete(node.DriverInternalInfo, "agent_work_in_flight")

	case domain.VerbAdopt:
		if ps, err := e.driver.GetPowerState(ctx, ep); err == nil {
			node.PowerState = ps
		}

	case domain.VerbService:
		steps := extractStoredSteps(node.DriverInternalInfo["service_steps"])
		oobSteps, inBandSteps := partitionSteps(steps)
		if len(oobSteps) > 0 {
			taskErr = e.executeOutOfBandSteps(ctx, node, ep, oobSteps)
		}
		if taskErr == nil && len(inBandSteps) > 0 && e.agent != nil {
			node.DriverInternalInfo["service_steps"] = inBandSteps
			taskErr = e.bootIPARamdisk(ctx, node, ep)
			if taskErr == nil {
				waitState = domain.StateServiceWait
			}
		} else if taskErr == nil {
			node.ServiceStep = map[string]any{}
			delete(node.DriverInternalInfo, "service_steps")
		}
	}

	if ctx.Err() != nil {
		return
	}

	delete(node.DriverInternalInfo, "active_river_job_id")
	now := time.Now().UTC()
	node.UpdatedAt = &now
	node.ProvisionUpdatedAt = &now

	if taskErr != nil {
		msg := fmt.Sprintf("provision action %s failed: %v", verb, taskErr)
		node.LastError = &msg
		node.TargetProvisionState = ""
		node.ProvisionState = failureStateFor(tr.NextState)
		e.logger.Error("provision task failed", "node_uuid", nodeUUID, "verb", verb, "err", taskErr)
	} else if waitState != "" {
		node.LastError = nil
		node.ProvisionState = waitState
		node.TargetProvisionState = tr.TargetState
		e.logger.Info("node waiting for IPA callback", "node_uuid", nodeUUID, "state", waitState, "target", tr.TargetState)
	} else {
		node.LastError = nil
		node.ProvisionState = tr.TargetState
		node.TargetProvisionState = ""
		e.logger.Info("provision task completed", "node_uuid", nodeUUID, "state", node.ProvisionState)
	}

	if err := e.store.UpdateNode(ctx, node); err != nil {
		e.logger.Error("failed to persist provision task state", "node_uuid", nodeUUID, "state", node.ProvisionState, "err", err)
	}
}

func (e *Engine) deployNode(ctx context.Context, node *domain.Node, ep bmc.Endpoint) error {
	if e.deploySem != nil {
		select {
		case e.deploySem <- struct{}{}:
			defer func() { <-e.deploySem }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	bootISO, _ := node.InstanceInfo["boot_iso"].(string)
	isLiveISO := node.DeployInterface == "ramdisk" || bootISO != ""

	if isLiveISO && bootISO != "" {
		isoURL := bootISO
		// Cache and verify the ISO locally unless caller explicitly requested direct BMC download.
		downloadSource, _ := node.InstanceInfo["image_download_source"].(string)
		if e.media != nil && !strings.EqualFold(downloadSource, "http") {
			checksum, _ := node.InstanceInfo["image_checksum"].(string)
			algo, _ := node.InstanceInfo["image_os_hash_algo"].(string)
			if hVal, ok := node.InstanceInfo["image_os_hash_value"].(string); ok && hVal != "" {
				checksum = hVal
			}
			cached, err := e.media.EnsureCachedImage(ctx, bootISO, checksum, algo)
			if err != nil {
				return fmt.Errorf("prepare live-iso: %w", err)
			}
			isoURL = cached
		}

		if err := e.driver.AttachVirtualMedia(ctx, ep, "cdrom", isoURL); err != nil {
			e.metrics.ObserveBMCCall("deploy_attach_vmedia", err)
			return fmt.Errorf("attach live-iso virtual media: %w", err)
		}
		e.metrics.ObserveBMCCall("deploy_attach_vmedia", nil)

		// Attach configdrive ISO to secondary USB/RemovableDisk slot if present.
		if cdURL, ok := node.DriverInternalInfo["configdrive_url"].(string); ok && cdURL != "" {
			if err := e.driver.AttachVirtualMedia(ctx, ep, "usb", cdURL); err != nil {
				e.logger.Warn("failed to attach configdrive to secondary virtual media slot",
					"node_uuid", node.UUID, "err", err)
			}
		}

		bootCfg := bmc.BootConfig{
			Device:     "cdrom",
			Persistent: true,
			Mode:       node.BootMode,
			SecureBoot: node.SecureBoot,
		}
		if err := e.driver.SetBootDevice(ctx, ep, bootCfg); err != nil {
			e.metrics.ObserveBMCCall("deploy_set_boot", err)
			return fmt.Errorf("set cdrom boot device: %w", err)
		}
		e.metrics.ObserveBMCCall("deploy_set_boot", nil)
	}

	powerTarget := "power on"
	if ps, err := e.driver.GetPowerState(ctx, ep); err == nil && ps == domain.PowerOn {
		powerTarget = "rebooting"
	}
	if err := e.driver.SetPowerState(ctx, ep, powerTarget); err != nil {
		e.metrics.ObserveBMCCall("deploy_power_on", err)
		return err
	}
	e.metrics.ObserveBMCCall("deploy_power_on", nil)
	node.PowerState = domain.PowerOn
	return nil
}

func useOutOfBandInspect(node *domain.Node, hasAgent bool) bool {
	switch strings.ToLower(strings.TrimSpace(node.InspectInterface)) {
	case "redfish", "idrac-redfish", "idrac", "no-inspect":
		return true
	case "agent", "inspector":
		return !hasAgent
	default:
		return !hasAgent
	}
}

func (e *Engine) inspectNodeOutOfBand(ctx context.Context, node *domain.Node, ep bmc.Endpoint) error {
	if strings.EqualFold(strings.TrimSpace(node.InspectInterface), "no-inspect") {
		done := time.Now().UTC()
		node.InspectionFinishedAt = &done
		return nil
	}

	inv, err := e.driver.InspectHardware(ctx, ep)
	e.metrics.ObserveBMCCall("inspect_hardware", err)
	if err != nil {
		return fmt.Errorf("out-of-band redfish inspection: %w", err)
	}
	if inv == nil {
		inv = &domain.Inventory{Inventory: map[string]any{}, PluginData: map[string]any{}}
	}
	if inv.Inventory == nil {
		inv.Inventory = map[string]any{}
	}
	if inv.PluginData == nil {
		inv.PluginData = map[string]any{}
	}
	if err := e.store.SaveInventory(ctx, node.UUID, inv); err != nil {
		return fmt.Errorf("save redfish inventory: %w", err)
	}

	populateNodePropertiesFromInventory(node, inv.Inventory)
	macs := extractMACsFromInventory(inv.Inventory)
	e.ensurePortsForMACs(ctx, node.UUID, macs, "marto-redfish-inspection")

	if bios, err := e.driver.GetBIOSSettings(ctx, ep); err == nil {
		_ = e.store.SaveBIOSSettings(ctx, node.UUID, bios)
	}
	if fw, err := e.driver.GetFirmwareComponents(ctx, ep); err == nil {
		_ = e.store.SaveFirmwareComponents(ctx, node.UUID, fw)
	}
	if ps, err := e.driver.GetPowerState(ctx, ep); err == nil {
		node.PowerState = ps
	}
	if h, err := e.driver.GetHealth(ctx, ep); err == nil {
		node.Health = h
	}

	done := time.Now().UTC()
	node.InspectionFinishedAt = &done
	e.logger.Info("out-of-band redfish inspection completed",
		"node_uuid", node.UUID,
		"inspect_interface", node.InspectInterface,
		"discovered_macs", len(macs),
	)
	return nil
}

func hasConfigDrive(raw any) bool {
	if raw == nil {
		return false
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v) != ""
	case map[string]any:
		return len(v) > 0
	default:
		return true
	}
}

func failureStateFor(inProgress domain.ProvisionState) domain.ProvisionState {
	switch inProgress {
	case domain.StateVerifying:
		return domain.StateEnroll
	case domain.StateInspecting, domain.StateInspectWait:
		return domain.StateInspectFailed
	case domain.StateCleaning, domain.StateCleanWait:
		return domain.StateCleanFailed
	case domain.StateDeploying, domain.StateWaitCallback:
		return domain.StateDeployFailed
	case domain.StateDeleting:
		return domain.StateError
	case domain.StateAdopting:
		return domain.StateAdoptFailed
	case domain.StateServicing, domain.StateServiceWait:
		return domain.StateServiceFailed
	default:
		return domain.StateError
	}
}

// GetBootDevice returns the BMC's current boot device configuration.
func (e *Engine) GetBootDevice(ctx context.Context, ident string) (bmc.BootConfig, error) {
	node, err := e.store.GetNode(ctx, ident)
	if err != nil {
		return bmc.BootConfig{}, err
	}
	cfg, err := e.driver.GetBootDevice(ctx, EndpointFromNode(node))
	e.metrics.ObserveBMCCall("get_boot_device", err)
	return cfg, err
}

// SetBootDevice configures the BMC boot device and persistence.
func (e *Engine) SetBootDevice(ctx context.Context, ident string, cfg bmc.BootConfig) error {
	node, err := e.store.GetNode(ctx, ident)
	if err != nil {
		return err
	}
	unlock := e.lockNode(node.UUID)
	defer unlock()

	err = e.driver.SetBootDevice(ctx, EndpointFromNode(node), cfg)
	e.metrics.ObserveBMCCall("set_boot_device", err)
	return err
}

// ListVirtualMedia returns currently attached virtual media (microversion 1.93).
func (e *Engine) ListVirtualMedia(ctx context.Context, ident string) ([]domain.VirtualMedia, error) {
	node, err := e.store.GetNode(ctx, ident)
	if err != nil {
		return nil, err
	}
	vms, err := e.driver.ListVirtualMedia(ctx, EndpointFromNode(node))
	e.metrics.ObserveBMCCall("list_vmedia", err)
	return vms, err
}

// AttachVirtualMedia attaches a virtual media image (microversion 1.89 / DataImage).
func (e *Engine) AttachVirtualMedia(ctx context.Context, ident string, vm domain.VirtualMedia) error {
	node, err := e.store.GetNode(ctx, ident)
	if err != nil {
		return err
	}
	if vm.ImageURL == "" {
		return domain.BadRequest("image_url is required")
	}
	if vm.DeviceType == "" {
		vm.DeviceType = "cdrom"
	}
	unlock := e.lockNode(node.UUID)
	defer unlock()

	err = e.driver.AttachVirtualMedia(ctx, EndpointFromNode(node), vm.DeviceType, vm.ImageURL)
	e.metrics.ObserveBMCCall("attach_vmedia", err)
	return err
}

// DetachVirtualMedia detaches one or all virtual media slots (microversion 1.89).
func (e *Engine) DetachVirtualMedia(ctx context.Context, ident string, deviceTypes []string) error {
	node, err := e.store.GetNode(ctx, ident)
	if err != nil {
		return err
	}
	unlock := e.lockNode(node.UUID)
	defer unlock()

	ep := EndpointFromNode(node)
	if len(deviceTypes) == 0 {
		err = e.driver.DetachVirtualMedia(ctx, ep, "")
		e.metrics.ObserveBMCCall("detach_vmedia", err)
		return err
	}
	for _, dt := range deviceTypes {
		if err := e.driver.DetachVirtualMedia(ctx, ep, dt); err != nil {
			e.metrics.ObserveBMCCall("detach_vmedia", err)
			return err
		}
	}
	e.metrics.ObserveBMCCall("detach_vmedia", nil)
	return nil
}

// SetBootMode updates a node's boot_mode (PUT /v1/nodes/{id}/states/boot_mode, microversion 1.76).
func (e *Engine) SetBootMode(ctx context.Context, ident, mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "uefi" && mode != "bios" {
		return domain.BadRequest("invalid boot_mode %q: must be 'uefi' or 'bios'", mode)
	}
	node, err := e.store.GetNode(ctx, ident)
	if err != nil {
		return err
	}
	unlock := e.lockNode(node.UUID)
	defer unlock()

	node, err = e.store.GetNode(ctx, node.UUID)
	if err != nil {
		return err
	}
	node.BootMode = mode
	now := time.Now().UTC()
	node.UpdatedAt = &now
	return e.store.UpdateNode(ctx, node)
}

// SetSecureBoot updates a node's secure_boot flag (PUT /v1/nodes/{id}/states/secure_boot, microversion 1.76).
func (e *Engine) SetSecureBoot(ctx context.Context, ident string, enabled bool) error {
	node, err := e.store.GetNode(ctx, ident)
	if err != nil {
		return err
	}
	unlock := e.lockNode(node.UUID)
	defer unlock()

	node, err = e.store.GetNode(ctx, node.UUID)
	if err != nil {
		return err
	}
	node.SecureBoot = &enabled
	now := time.Now().UTC()
	node.UpdatedAt = &now
	return e.store.UpdateNode(ctx, node)
}

// SetTargetRAIDConfig saves desired RAID layout (PUT /v1/nodes/{id}/states/raid).
func (e *Engine) SetTargetRAIDConfig(ctx context.Context, ident string, target map[string]any) error {
	node, err := e.store.GetNode(ctx, ident)
	if err != nil {
		return err
	}
	unlock := e.lockNode(node.UUID)
	defer unlock()

	node, err = e.store.GetNode(ctx, node.UUID)
	if err != nil {
		return err
	}
	if target == nil {
		target = map[string]any{}
	}
	node.TargetRAIDConfig = target
	now := time.Now().UTC()
	node.UpdatedAt = &now
	return e.store.UpdateNode(ctx, node)
}

// StartPowerSync periodically reconciles out-of-band BMC power_state and health (1.109).
func (e *Engine) StartPowerSync(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				e.SyncAllNodes(ctx)
				e.CheckHeartbeatTimeouts(ctx)
			}
		}
	}()
}

// SyncAllNodes refreshes power_state and health for due non-maintenance nodes.
// On PostgreSQL (store.SyncClaimer), nodes are claimed in shards via FOR UPDATE SKIP LOCKED
// and polled concurrently across a bounded worker pool for 100-1,000+ BMC scale.
func (e *Engine) SyncAllNodes(ctx context.Context) {
	var (
		nodes []*domain.Node
		err   error
	)
	if claimer, ok := e.store.(store.SyncClaimer); ok {
		nodes, err = claimer.ClaimNodesForPowerSync(ctx, 50, 60*time.Second)
	} else {
		maint := false
		nodes, err = e.store.ListNodes(ctx, store.NodeFilter{Maintenance: &maint})
	}
	if err != nil {
		e.logger.Error("power sync failed to fetch nodes", "err", err)
		return
	}

	const maxWorkers = 16
	sem := make(chan struct{}, maxWorkers)
	var wg sync.WaitGroup

	for _, n := range nodes {
		if n.ProvisionState == domain.StateEnroll {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		nodeID := n.UUID
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			unlock := e.lockNode(nodeID)
			defer unlock()
			current, err := e.store.GetNode(ctx, nodeID)
			if err != nil {
				return
			}
			ep := EndpointFromNode(current)
			changed := false
			if ps, err := e.driver.GetPowerState(ctx, ep); err == nil && ps != current.PowerState {
				current.PowerState = ps
				changed = true
			}
			if h, err := e.driver.GetHealth(ctx, ep); err == nil && h != current.Health {
				current.Health = h
				changed = true
			}
			if changed {
				now := time.Now().UTC()
				current.UpdatedAt = &now
				_ = e.store.UpdateNode(ctx, current)
			}
		}()
	}
	wg.Wait()
}
