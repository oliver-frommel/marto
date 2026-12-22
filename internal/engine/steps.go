package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/domain"
	"github.com/oliver-frommel/marto/internal/store"
)

// isOutOfBandStep reports whether a clean/service step runs directly over Redfish
// without requiring an in-band IPA ramdisk.
func isOutOfBandStep(st domain.Step) bool {
	switch strings.ToLower(st.Interface) {
	case "bios", "firmware":
		return true
	case "raid":
		// Hardware RAID via Redfish Storage unless explicitly targeting software RAID.
		if st.Args != nil {
			if ctrl, ok := st.Args["controller"].(string); ok && strings.EqualFold(ctrl, "software") {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func partitionSteps(steps []domain.Step) (oob, inBand []domain.Step) {
	for _, st := range steps {
		if isOutOfBandStep(st) {
			oob = append(oob, st)
		} else {
			inBand = append(inBand, st)
		}
	}
	return oob, inBand
}

// executeOutOfBandSteps executes Redfish BIOS, Firmware, and Hardware RAID steps
// (supporting Dell iDRAC LC Jobs, reboot orchestration, and inventory refresh).
func (e *Engine) executeOutOfBandSteps(ctx context.Context, node *domain.Node, ep bmc.Endpoint, steps []domain.Step) error {
	for _, st := range steps {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		node.CleanStep = map[string]any{"interface": st.Interface, "step": st.Step}
		switch strings.ToLower(st.Interface) {
		case "bios":
			if err := e.runBIOSStep(ctx, node, ep, st); err != nil {
				return err
			}
		case "firmware":
			if err := e.runFirmwareStep(ctx, node, ep, st); err != nil {
				return err
			}
		case "raid":
			if err := e.runRAIDStep(ctx, node, ep, st); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported out-of-band step %s.%s", st.Interface, st.Step)
		}
	}
	return nil
}

func (e *Engine) runBIOSStep(ctx context.Context, node *domain.Node, ep bmc.Endpoint, st domain.Step) error {
	switch st.Step {
	case "apply_configuration":
		settings := extractBIOSSettingsArg(st.Args)
		if len(settings) == 0 {
			return domain.BadRequest("bios.apply_configuration requires args.settings")
		}
		job, err := e.driver.ApplyBIOSSettings(ctx, ep, settings)
		e.metrics.ObserveBMCCall("apply_bios_settings", err)
		if err != nil {
			return fmt.Errorf("bios.apply_configuration: %w", err)
		}
		if err := e.waitForBMCJob(ctx, node, ep, job); err != nil {
			return fmt.Errorf("bios.apply_configuration job: %w", err)
		}
		if refreshed, err := e.driver.GetBIOSSettings(ctx, ep); err == nil {
			_ = e.store.SaveBIOSSettings(ctx, node.UUID, refreshed)
			if err := verifyBIOSSettingsApplied(settings, refreshed); err != nil {
				return fmt.Errorf("bios.apply_configuration verification: %w", err)
			}
		}
		return nil

	case "factory_reset":
		job, err := e.driver.ResetBIOS(ctx, ep)
		e.metrics.ObserveBMCCall("reset_bios", err)
		if err != nil {
			return fmt.Errorf("bios.factory_reset: %w", err)
		}
		if err := e.waitForBMCJob(ctx, node, ep, job); err != nil {
			return fmt.Errorf("bios.factory_reset job: %w", err)
		}
		if refreshed, err := e.driver.GetBIOSSettings(ctx, ep); err == nil {
			_ = e.store.SaveBIOSSettings(ctx, node.UUID, refreshed)
		}
		return nil

	default:
		return fmt.Errorf("unsupported bios step %q", st.Step)
	}
}

func (e *Engine) runFirmwareStep(ctx context.Context, node *domain.Node, ep bmc.Endpoint, st domain.Step) error {
	switch st.Step {
	case "update", "update_firmware":
		updates := extractFirmwareUpdatesArg(st.Args)
		if len(updates) == 0 {
			return domain.BadRequest("firmware.%s requires args.settings with url", st.Step)
		}
		for _, upd := range updates {
			imgURL := upd.url
			if e.media != nil && upd.url != "" {
				if cached, err := e.media.EnsureCachedImage(ctx, upd.url, upd.checksum, ""); err == nil {
					imgURL = cached
				}
			}
			var targets []string
			if upd.component != "" {
				targets = []string{upd.component}
			}
			job, err := e.driver.UpdateFirmware(ctx, ep, imgURL, targets)
			e.metrics.ObserveBMCCall("update_firmware", err)
			if err != nil {
				return fmt.Errorf("firmware.%s (%s): %w", st.Step, upd.component, err)
			}
			if err := e.waitForBMCJob(ctx, node, ep, job); err != nil {
				return fmt.Errorf("firmware.%s job: %w", st.Step, err)
			}
		}
		if refreshed, err := e.driver.GetFirmwareComponents(ctx, ep); err == nil {
			_ = e.store.SaveFirmwareComponents(ctx, node.UUID, refreshed)
		}
		return nil

	default:
		return fmt.Errorf("unsupported firmware step %q", st.Step)
	}
}

func (e *Engine) runRAIDStep(ctx context.Context, node *domain.Node, ep bmc.Endpoint, st domain.Step) error {
	switch st.Step {
	case "create_configuration":
		job, err := e.driver.ApplyRAIDConfig(ctx, ep, node.TargetRAIDConfig)
		e.metrics.ObserveBMCCall("apply_raid_config", err)
		if err != nil {
			return fmt.Errorf("raid.create_configuration: %w", err)
		}
		if err := e.waitForBMCJob(ctx, node, ep, job); err != nil {
			return fmt.Errorf("raid.create_configuration job: %w", err)
		}
		// Record applied RAID layout as current raid_config.
		node.RAIDConfig = node.TargetRAIDConfig
		return nil

	case "delete_configuration":
		job, err := e.driver.DeleteRAIDConfig(ctx, ep)
		e.metrics.ObserveBMCCall("delete_raid_config", err)
		if err != nil {
			return fmt.Errorf("raid.delete_configuration: %w", err)
		}
		if err := e.waitForBMCJob(ctx, node, ep, job); err != nil {
			return fmt.Errorf("raid.delete_configuration job: %w", err)
		}
		node.RAIDConfig = map[string]any{}
		return nil

	default:
		return fmt.Errorf("unsupported raid step %q", st.Step)
	}
}

func (e *Engine) waitForBMCJob(ctx context.Context, node *domain.Node, ep bmc.Endpoint, job *bmc.JobStatus) error {
	if job == nil || job.ID == "" {
		return nil
	}
	if strings.EqualFold(job.State, "Completed") {
		return nil
	}
	if strings.EqualFold(job.State, "Failed") || strings.EqualFold(job.State, "CompletedWithErrors") {
		return fmt.Errorf("bmc job %s failed: %s", job.ID, job.Message)
	}

	// Persist active job ID so RecoverOnStartup can resume if marto restarts.
	node.DriverInternalInfo["active_bmc_job_id"] = job.ID
	if err := e.store.UpdateNode(ctx, node); err != nil {
		e.logger.Warn("failed to persist active_bmc_job_id", "node_uuid", node.UUID, "job_id", job.ID, "err", err)
	}
	defer func() {
		delete(node.DriverInternalInfo, "active_bmc_job_id")
	}()

	if job.RebootNeed {
		if err := e.driver.SetPowerState(ctx, ep, "rebooting"); err != nil {
			e.logger.Warn("reboot for BMC job failed (will continue polling)", "node_uuid", node.UUID, "job_id", job.ID, "err", err)
		}
	}

	pollInterval := e.jobPollInterval
	if pollInterval <= 0 {
		pollInterval = 3 * time.Second
	}
	jobTimeout := e.jobTimeout
	if jobTimeout <= 0 {
		jobTimeout = 30 * time.Minute
	}
	maxErrs := e.maxPollErrors
	if maxErrs <= 0 {
		maxErrs = 20
	}

	pollCtx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	consecutiveErrs := 0
	for {
		status, err := e.driver.PollJob(pollCtx, ep, job.ID)
		if err != nil {
			if pollCtx.Err() != nil {
				return fmt.Errorf("bmc job %s timed out or cancelled: %w", job.ID, pollCtx.Err())
			}
			consecutiveErrs++
			e.logger.Warn("transient error polling BMC job (will retry)",
				"node_uuid", node.UUID,
				"job_id", job.ID,
				"consecutive_errors", consecutiveErrs,
				"max_errors", maxErrs,
				"err", err,
			)
			if consecutiveErrs >= maxErrs {
				return fmt.Errorf("bmc job %s failed after %d consecutive poll errors: %w", job.ID, consecutiveErrs, err)
			}
		} else {
			consecutiveErrs = 0
			switch strings.ToLower(status.State) {
			case "completed", "ok":
				return nil
			case "failed", "completedwitherrors", "exception", "killed":
				return fmt.Errorf("bmc job %s failed (%s): %s", job.ID, status.State, status.Message)
			}
		}
		select {
		case <-pollCtx.Done():
			return fmt.Errorf("bmc job %s timed out or cancelled: %w", job.ID, pollCtx.Err())
		case <-ticker.C:
		}
	}
}

// ClearStaleInFlight clears stale agent_work_in_flight flags on wait-state nodes
// during startup (safe under River HA because it does not cancel active River jobs).
func (e *Engine) ClearStaleInFlight(ctx context.Context) error {
	nodes, err := e.store.ListNodes(ctx, store.NodeFilter{})
	if err != nil {
		return err
	}
	for _, n := range nodes {
		switch n.ProvisionState {
		case domain.StateWaitCallback, domain.StateCleanWait, domain.StateInspectWait, domain.StateServiceWait:
			if _, ok := n.DriverInternalInfo["agent_work_in_flight"]; ok {
				unlock := e.lockNode(n.UUID)
				if current, err := e.store.GetNode(ctx, n.UUID); err == nil {
					delete(current.DriverInternalInfo, "agent_work_in_flight")
					if err := e.store.UpdateNode(ctx, current); err != nil {
						e.logger.Warn("failed to clear stale agent_work_in_flight", "node_uuid", current.UUID, "err", err)
					}
				}
				unlock()
			}
		}
	}
	return nil
}

// RecoverOnStartup reconciles nodes that were mid-transition when marto restarted.
// Wait states (inspect wait, clean wait, wait call-back, service wait) are preserved
// so running IPA ramdisks resume seamlessly on their next heartbeat.
func (e *Engine) RecoverOnStartup(ctx context.Context) error {
	nodes, err := e.store.ListNodes(ctx, store.NodeFilter{})
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, n := range nodes {
		switch n.ProvisionState {
		case domain.StateVerifying, domain.StateInspecting, domain.StateCleaning,
			domain.StateDeploying, domain.StateDeleting, domain.StateAdopting, domain.StateServicing:
			unlock := e.lockNode(n.UUID)
			current, err := e.store.GetNode(ctx, n.UUID)
			if err == nil && current.ProvisionState == n.ProvisionState {
				msg := fmt.Sprintf("interrupted by marto restart while in state %q", current.ProvisionState)
				current.LastError = &msg
				current.ProvisionState = failureStateFor(current.ProvisionState)
				current.TargetProvisionState = ""
				current.UpdatedAt = &now
				delete(current.DriverInternalInfo, "agent_work_in_flight")
				_ = e.store.UpdateNode(ctx, current)
				e.logger.Warn("recovered interrupted node on startup",
					"node_uuid", current.UUID,
					"recovered_state", current.ProvisionState,
				)
			}
			unlock()
		case domain.StateWaitCallback, domain.StateCleanWait, domain.StateInspectWait, domain.StateServiceWait:
			// Clear stale in-flight guard so the next IPA heartbeat can resume work.
			if _, ok := n.DriverInternalInfo["agent_work_in_flight"]; ok {
				unlock := e.lockNode(n.UUID)
				if current, err := e.store.GetNode(ctx, n.UUID); err == nil {
					delete(current.DriverInternalInfo, "agent_work_in_flight")
					_ = e.store.UpdateNode(ctx, current)
				}
				unlock()
			}
		}
	}
	return nil
}

func verifyBIOSSettingsApplied(requested map[string]any, actual []domain.BIOSSetting) error {
	live := make(map[string]any, len(actual))
	for _, s := range actual {
		live[s.Name] = s.Value
	}
	var mismatches []string
	for k, want := range requested {
		got, ok := live[k]
		if !ok {
			mismatches = append(mismatches, fmt.Sprintf("%s: missing after apply (want %v)", k, want))
			continue
		}
		if fmt.Sprintf("%v", got) != fmt.Sprintf("%v", want) {
			mismatches = append(mismatches, fmt.Sprintf("%s: got %v, want %v", k, got, want))
		}
	}
	if len(mismatches) > 0 {
		return fmt.Errorf("bmc reported BIOS job completed but attributes did not match: %s", strings.Join(mismatches, "; "))
	}
	return nil
}

func extractBIOSSettingsArg(args map[string]any) map[string]any {
	out := map[string]any{}
	if args == nil {
		return out
	}
	// Metal3 BMO sends settings as [{"name": "BootMode", "value": "Uefi"}, ...]
	if list, ok := args["settings"].([]any); ok {
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				if name, ok := m["name"].(string); ok && name != "" {
					out[name] = m["value"]
				}
			}
		}
	}
	if m, ok := args["settings"].(map[string]any); ok {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

type firmwareUpdateItem struct {
	component string
	url       string
	checksum  string
}

func extractFirmwareUpdatesArg(args map[string]any) []firmwareUpdateItem {
	if args == nil {
		return nil
	}
	var out []firmwareUpdateItem
	if list, ok := args["settings"].([]any); ok {
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				u, _ := m["url"].(string)
				comp, _ := m["component"].(string)
				chk, _ := m["checksum"].(string)
				if u != "" {
					out = append(out, firmwareUpdateItem{component: comp, url: u, checksum: chk})
				}
			}
		}
	}
	if u, ok := args["url"].(string); ok && u != "" {
		comp, _ := args["component"].(string)
		chk, _ := args["checksum"].(string)
		out = append(out, firmwareUpdateItem{component: comp, url: u, checksum: chk})
	}
	return out
}
