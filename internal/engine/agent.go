package engine

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/oliver-frommel/marto/internal/agent"
	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/domain"
	"github.com/oliver-frommel/marto/internal/media"
	"github.com/oliver-frommel/marto/internal/store"
)

// AgentConfig configures IPA ramdisk callbacks, fast-track, and watchdogs.
type AgentConfig struct {
	APIURL           string        // External marto API URL passed to IPA kernel cmdline
	DefaultIPAISO    string        // Optional default IPA boot ISO URL
	FastTrack        bool          // Allow reusing a live heartbeating IPA without rebooting
	HeartbeatTimeout time.Duration // Default 60s (matches Ironic agent.heartbeat_timeout)
}

// ContinueInspectionRequest is posted by IPA to /v1/continue_inspection.
type ContinueInspectionRequest struct {
	NodeUUID   string         `json:"node_uuid,omitempty"`
	BMCAddress string         `json:"bmc_address,omitempty"`
	Inventory  map[string]any `json:"inventory"`
	PluginData map[string]any `json:"plugin_data,omitempty"`
}

// SetAgentClient attaches the in-band ramdisk agent client (IPA in v1, Go agent in Phase 5).
func (e *Engine) SetAgentClient(cli agent.Client, cfg AgentConfig) {
	if cfg.HeartbeatTimeout <= 0 {
		cfg.HeartbeatTimeout = 60 * time.Second
	}
	e.agent = cli
	e.agentCfg = cfg
}

// LookupNode resolves a booted IPA ramdisk's node identity by UUID or NIC MAC addresses,
// issues a per-boot agent_token, and returns the Ironic /v1/lookup payload.
func (e *Engine) LookupNode(ctx context.Context, req agent.LookupRequest) (*agent.LookupResponse, error) {
	node, err := e.findNodeForAgent(ctx, req.NodeUUID, req.Addresses, "")
	if err != nil {
		return nil, err
	}

	unlock := e.lockNode(node.UUID)
	defer unlock()

	node, err = e.store.GetNode(ctx, node.UUID)
	if err != nil {
		return nil, err
	}

	if !e.canAgentLookup(node) {
		return nil, domain.NotFound("node %s is in state %q and not accepting agent lookup", node.UUID, node.ProvisionState)
	}

	token, _ := node.DriverInternalInfo["agent_token"].(string)
	if token == "" {
		token = newAgentToken()
		node.DriverInternalInfo["agent_token"] = token
	}
	now := time.Now().UTC()
	node.DriverInternalInfo["agent_last_lookup"] = now.Format(time.RFC3339)
	node.UpdatedAt = &now
	if err := e.store.UpdateNode(ctx, node); err != nil {
		return nil, err
	}

	// Marshal node as map for Ironic lookup response format.
	rawNode, _ := json.Marshal(node)
	var nodeMap map[string]any
	_ = json.Unmarshal(rawNode, &nodeMap)

	hbSec := int(e.agentCfg.HeartbeatTimeout.Seconds())
	if hbSec <= 0 {
		hbSec = 60
	}
	return &agent.LookupResponse{
		Node: nodeMap,
		Config: map[string]any{
			"heartbeat_timeout":    hbSec,
			"agent_token":          token,
			"agent_token_required": true,
		},
	}, nil
}

// HandleHeartbeat records an IPA heartbeat and drives pending clean/deploy/service work.
func (e *Engine) HandleHeartbeat(ctx context.Context, nodeUUID string, req agent.HeartbeatRequest) error {
	node, err := e.store.GetNode(ctx, nodeUUID)
	if err != nil {
		return err
	}

	unlock := e.lockNode(node.UUID)
	node, err = e.store.GetNode(ctx, node.UUID)
	if err != nil {
		unlock()
		return err
	}

	expectedToken, _ := node.DriverInternalInfo["agent_token"].(string)
	if expectedToken != "" {
		if subtle.ConstantTimeCompare([]byte(expectedToken), []byte(req.AgentToken)) != 1 {
			unlock()
			return &domain.APIError{
				StatusCode: 401,
				FaultCode:  "Client",
				Message:    "invalid agent_token for heartbeat",
			}
		}
	} else if req.AgentToken != "" {
		node.DriverInternalInfo["agent_token"] = req.AgentToken
	}

	now := time.Now().UTC()
	if req.CallbackURL != "" {
		node.DriverInternalInfo["agent_url"] = req.CallbackURL
	}
	if req.AgentVersion != "" {
		node.DriverInternalInfo["agent_version"] = req.AgentVersion
	}
	if req.AgentStatus != "" {
		node.DriverInternalInfo["agent_status"] = req.AgentStatus
	}
	node.DriverInternalInfo["agent_last_heartbeat"] = now.Format(time.RFC3339)
	node.UpdatedAt = &now

	// Check whether we should dispatch an async in-band step execution on this heartbeat.
	state := node.ProvisionState
	inFlight, _ := node.DriverInternalInfo["agent_work_in_flight"].(bool)
	shouldDispatch := e.agent != nil && !inFlight && (state == domain.StateWaitCallback || state == domain.StateCleanWait || state == domain.StateServiceWait)
	if shouldDispatch {
		node.DriverInternalInfo["agent_work_in_flight"] = true
	}

	if err := e.store.UpdateNode(ctx, node); err != nil {
		unlock()
		return err
	}
	unlock()

	if shouldDispatch {
		if e.dispatcher != nil {
			return e.dispatcher.EnqueueAgentWorkflow(ctx, AgentWorkflowTask{
				NodeUUID:      node.UUID,
				ExpectedState: state,
			})
		}
		taskCtx, cancel := context.WithCancel(context.Background())
		e.registerActiveTask(node.UUID, cancel)
		id := node.UUID
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			defer e.clearActiveTask(id, cancel)
			e.RunAgentWorkflow(taskCtx, id, state)
		}()
	}

	return nil
}

// ContinueInspection processes built-in IPA hardware inspection data (/v1/continue_inspection),
// persists normalized inventory, creates/updates ports, and completes inspection.
func (e *Engine) ContinueInspection(ctx context.Context, req ContinueInspectionRequest) (string, error) {
	macs := extractMACsFromInventory(req.Inventory)
	node, err := e.findNodeForAgent(ctx, req.NodeUUID, macs, req.BMCAddress)
	if err != nil {
		return "", err
	}

	unlock := e.lockNode(node.UUID)
	defer unlock()

	node, err = e.store.GetNode(ctx, node.UUID)
	if err != nil {
		return "", err
	}

	inv := &domain.Inventory{
		Inventory:  req.Inventory,
		PluginData: req.PluginData,
	}
	if inv.Inventory == nil {
		inv.Inventory = map[string]any{}
	}
	if inv.PluginData == nil {
		inv.PluginData = map[string]any{}
	}
	if err := e.store.SaveInventory(ctx, node.UUID, inv); err != nil {
		return "", err
	}

	// Update node properties from hardware inventory (cpus, memory_mb, local_gb, cpu_arch).
	populateNodePropertiesFromInventory(node, req.Inventory)

	// Ensure discovered NIC MACs exist as Ports on the node.
	e.ensurePortsForMACs(ctx, node.UUID, macs, "marto-inspection")

	// Sync out-of-band BIOS & Firmware inventory as part of inspection.
	ep := EndpointFromNode(node)
	if bios, err := e.driver.GetBIOSSettings(ctx, ep); err == nil {
		_ = e.store.SaveBIOSSettings(ctx, node.UUID, bios)
	}
	if fw, err := e.driver.GetFirmwareComponents(ctx, ep); err == nil {
		_ = e.store.SaveFirmwareComponents(ctx, node.UUID, fw)
	}
	if !e.agentCfg.FastTrack {
		_ = e.driver.DetachVirtualMedia(ctx, ep, "cdrom")
	}

	now := time.Now().UTC()
	node.InspectionFinishedAt = &now
	node.UpdatedAt = &now
	node.ProvisionUpdatedAt = &now
	node.LastError = nil
	if node.ProvisionState == domain.StateInspecting || node.ProvisionState == domain.StateInspectWait {
		node.ProvisionState = domain.StateManageable
		node.TargetProvisionState = ""
	}
	if err := e.store.UpdateNode(ctx, node); err != nil {
		return "", err
	}
	e.logger.Info("in-band hardware inspection completed", "node_uuid", node.UUID, "discovered_macs", len(macs))
	return node.UUID, nil
}

// bootIPARamdisk mounts the IPA boot ISO via Redfish virtual media and reboots/powers on the node,
// unless fast-track detects an active heartbeating agent.
func (e *Engine) bootIPARamdisk(ctx context.Context, node *domain.Node, ep bmc.Endpoint) error {
	if e.isFastTrackReady(node) {
		e.logger.Info("fast-track active: reusing running IPA ramdisk", "node_uuid", node.UUID)
		return nil
	}

	baseISO, _ := node.DriverInfo["deploy_iso"].(string)
	if baseISO == "" {
		baseISO = e.agentCfg.DefaultIPAISO
	}

	isoURL := baseISO
	if e.media != nil {
		var netDataBytes []byte
		if len(node.NetworkData) > 0 {
			netDataBytes, _ = json.Marshal(node.NetworkData)
		}
		kargs := []string{
			"ipa-api-url=" + e.agentCfg.APIURL,
			"marto-node-uuid=" + node.UUID,
		}
		if node.ProvisionState == domain.StateInspecting {
			kargs = append(kargs, "ipa-inspection-collectors=default,extra-hardware,logs")
		}
		built, err := e.media.BuildBootISO(ctx, media.BootISOOptions{
			BaseISOURL:  baseISO,
			NodeUUID:    node.UUID,
			APIURL:      e.agentCfg.APIURL,
			KernelArgs:  kargs,
			NetworkData: netDataBytes,
		})
		if err != nil {
			return fmt.Errorf("build ramdisk boot ISO: %w", err)
		}
		isoURL = built
	}
	if isoURL == "" {
		return fmt.Errorf("no ramdisk boot ISO configured (set driver_info.deploy_iso or --ipa-iso)")
	}

	// Issue fresh agent token for this boot session.
	node.DriverInternalInfo["agent_token"] = newAgentToken()
	delete(node.DriverInternalInfo, "agent_work_in_flight")

	if err := e.driver.AttachVirtualMedia(ctx, ep, "cdrom", isoURL); err != nil {
		return fmt.Errorf("attach IPA virtual media: %w", err)
	}
	if err := e.driver.SetBootDevice(ctx, ep, bmc.BootConfig{
		Device:     "cdrom",
		Persistent: false,
		Mode:       node.BootMode,
		SecureBoot: node.SecureBoot,
	}); err != nil {
		return fmt.Errorf("set cdrom boot for IPA: %w", err)
	}

	target := "power on"
	if ps, err := e.driver.GetPowerState(ctx, ep); err == nil && ps == domain.PowerOn {
		target = "rebooting"
	}
	if err := e.driver.SetPowerState(ctx, ep, target); err != nil {
		return fmt.Errorf("power cycle for IPA: %w", err)
	}
	node.PowerState = domain.PowerOn
	return nil
}

// RunAgentWorkflow executes IPA in-band steps when a heartbeat arrives for a waiting node.
func (e *Engine) RunAgentWorkflow(ctx context.Context, nodeUUID string, expectedState domain.ProvisionState) {
	node, err := e.store.GetNode(ctx, nodeUUID)
	if err != nil {
		return
	}
	callbackURL, _ := node.DriverInternalInfo["agent_url"].(string)
	token, _ := node.DriverInternalInfo["agent_token"].(string)
	ep := EndpointFromNode(node)

	var wfErr error
	switch expectedState {
	case domain.StateCleanWait:
		wfErr = e.executeIPACleanSteps(ctx, node, callbackURL, token)
	case domain.StateWaitCallback:
		wfErr = e.executeIPADiskDeploy(ctx, node, ep, callbackURL, token)
	case domain.StateServiceWait:
		wfErr = e.executeIPAServiceSteps(ctx, node, callbackURL, token)
	}

	// Re-acquire lock to commit final state (skip if aborted while running).
	unlock := e.lockNode(nodeUUID)
	defer unlock()

	current, err := e.store.GetNode(ctx, nodeUUID)
	if err != nil {
		return
	}
	delete(current.DriverInternalInfo, "agent_work_in_flight")

	if ctx.Err() != nil || current.ProvisionState != expectedState {
		_ = e.store.UpdateNode(context.Background(), current)
		return
	}

	now := time.Now().UTC()
	current.UpdatedAt = &now
	current.ProvisionUpdatedAt = &now

	if wfErr != nil {
		msg := fmt.Sprintf("agent workflow in state %s failed: %v", expectedState, wfErr)
		current.LastError = &msg
		current.ProvisionState = failureStateFor(expectedState)
		current.TargetProvisionState = ""
		e.logger.Error("agent workflow failed", "node_uuid", nodeUUID, "state", expectedState, "err", wfErr)
	} else {
		target := current.TargetProvisionState
		if target == "" {
			switch expectedState {
			case domain.StateCleanWait:
				target = domain.StateManageable
			case domain.StateWaitCallback, domain.StateServiceWait:
				target = domain.StateActive
			}
		}
		current.LastError = nil
		current.ProvisionState = target
		current.TargetProvisionState = ""
		current.CleanStep = map[string]any{}
		current.DeployStep = map[string]any{}
		current.ServiceStep = map[string]any{}
		if target == domain.StateActive {
			current.PowerState = domain.PowerOn
		}
		e.logger.Info("agent workflow completed", "node_uuid", nodeUUID, "state", current.ProvisionState)
	}
	_ = e.store.UpdateNode(context.Background(), current)
}

func (e *Engine) executeIPACleanSteps(ctx context.Context, node *domain.Node, callbackURL, token string) error {
	steps := extractStoredSteps(node.DriverInternalInfo["clean_steps"])
	if len(steps) == 0 {
		// Default automated cleaning step matching Ironic & Metal3 BMO.
		steps = []domain.Step{{Interface: "deploy", Step: "erase_devices_metadata"}}
	}
	for _, st := range steps {
		cmdName := st.Interface + "." + st.Step
		if st.Interface == "deploy" && (st.Step == "erase_devices" || st.Step == "erase_devices_metadata") {
			cmdName = "clean." + st.Step
		}
		if _, err := e.agent.ExecuteCommand(ctx, callbackURL, token, cmdName, st.Args); err != nil {
			return fmt.Errorf("clean step %s: %w", cmdName, err)
		}
	}
	return nil
}

func (e *Engine) executeIPADiskDeploy(ctx context.Context, node *domain.Node, ep bmc.Endpoint, callbackURL, token string) error {
	if e.deploySem != nil {
		select {
		case e.deploySem <- struct{}{}:
			defer func() { <-e.deploySem }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	imageSource, _ := node.InstanceInfo["image_source"].(string)
	if imageSource == "" {
		return fmt.Errorf("instance_info.image_source is required for disk deployment")
	}
	checksum, _ := node.InstanceInfo["image_checksum"].(string)
	hashAlgo, _ := node.InstanceInfo["image_os_hash_algo"].(string)
	if hv, ok := node.InstanceInfo["image_os_hash_value"].(string); ok && hv != "" {
		checksum = hv
	}
	diskFormat, _ := node.InstanceInfo["image_disk_format"].(string)
	if diskFormat == "" {
		diskFormat = "raw"
	}

	servedURL := imageSource
	downloadSource, _ := node.InstanceInfo["image_download_source"].(string)
	if e.media != nil && !strings.EqualFold(downloadSource, "http") {
		cached, err := e.media.EnsureCachedImage(ctx, imageSource, checksum, hashAlgo)
		if err != nil {
			return fmt.Errorf("cache disk image: %w", err)
		}
		servedURL = cached
	}

	imageInfo := map[string]any{
		"id":            node.UUID,
		"urls":          []string{servedURL},
		"checksum":      checksum,
		"os_hash_algo":  hashAlgo,
		"os_hash_value": checksum,
		"disk_format":   diskFormat,
	}
	if hints, ok := node.Properties["root_device"]; ok && hints != nil {
		imageInfo["root_device_hints"] = hints
	}

	// 1. Prepare / stream image onto target disk via IPA
	if _, err := e.agent.ExecuteCommand(ctx, callbackURL, token, "standby.prepare_image", map[string]any{
		"image_info": imageInfo,
	}); err != nil {
		return fmt.Errorf("standby.prepare_image: %w", err)
	}

	// 2. Write image + optional configdrive partition
	writeParams := map[string]any{"image_info": imageInfo}
	if cdURL, ok := node.DriverInternalInfo["configdrive_url"].(string); ok && cdURL != "" {
		writeParams["configdrive"] = cdURL
	}
	if _, err := e.agent.ExecuteCommand(ctx, callbackURL, token, "deploy.write_image", writeParams); err != nil {
		return fmt.Errorf("deploy.write_image: %w", err)
	}

	// 3. Configure local UEFI/GRUB bootloader
	bootMode := node.BootMode
	if bootMode == "" {
		bootMode = "uefi"
	}
	if _, err := e.agent.ExecuteCommand(ctx, callbackURL, token, "deploy.install_bootloader", map[string]any{
		"boot_mode": bootMode,
	}); err != nil {
		return fmt.Errorf("deploy.install_bootloader: %w", err)
	}

	// 4. Run any custom deploy_steps requested by BMO
	for _, st := range extractStoredSteps(node.DriverInternalInfo["deploy_steps"]) {
		cmdName := st.Interface + "." + st.Step
		if _, err := e.agent.ExecuteCommand(ctx, callbackURL, token, cmdName, st.Args); err != nil {
			return fmt.Errorf("deploy step %s: %w", cmdName, err)
		}
	}

	// 5. Eject IPA virtual media, set local disk boot, and reboot into installed OS
	_ = e.driver.DetachVirtualMedia(ctx, ep, "cdrom")
	if err := e.driver.SetBootDevice(ctx, ep, bmc.BootConfig{
		Device:     "disk",
		Persistent: true,
		Mode:       bootMode,
		SecureBoot: node.SecureBoot,
	}); err != nil {
		return fmt.Errorf("set local disk boot: %w", err)
	}
	return e.driver.SetPowerState(ctx, ep, "rebooting")
}

func (e *Engine) executeIPAServiceSteps(ctx context.Context, node *domain.Node, callbackURL, token string) error {
	for _, st := range extractStoredSteps(node.DriverInternalInfo["service_steps"]) {
		cmdName := st.Interface + "." + st.Step
		if _, err := e.agent.ExecuteCommand(ctx, callbackURL, token, cmdName, st.Args); err != nil {
			return fmt.Errorf("service step %s: %w", cmdName, err)
		}
	}
	return nil
}

// CheckHeartbeatTimeouts fails nodes stuck in wait states past HeartbeatTimeout.
func (e *Engine) CheckHeartbeatTimeouts(ctx context.Context) {
	if e.agentCfg.HeartbeatTimeout <= 0 {
		return
	}
	nodes, err := e.store.ListNodes(ctx, store.NodeFilter{})
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for _, n := range nodes {
		switch n.ProvisionState {
		case domain.StateWaitCallback, domain.StateCleanWait, domain.StateInspectWait, domain.StateServiceWait:
		default:
			continue
		}
		refTime := n.ProvisionUpdatedAt
		if hbStr, ok := n.DriverInternalInfo["agent_last_heartbeat"].(string); ok {
			if parsed, err := time.Parse(time.RFC3339, hbStr); err == nil {
				refTime = &parsed
			}
		}
		if refTime == nil || now.Sub(*refTime) <= e.agentCfg.HeartbeatTimeout {
			continue
		}
		unlock := e.lockNode(n.UUID)
		current, err := e.store.GetNode(ctx, n.UUID)
		if err == nil && current.ProvisionState == n.ProvisionState {
			msg := fmt.Sprintf("agent heartbeat timed out after %s in state %s", e.agentCfg.HeartbeatTimeout, current.ProvisionState)
			current.LastError = &msg
			current.ProvisionState = failureStateFor(current.ProvisionState)
			current.TargetProvisionState = ""
			current.UpdatedAt = &now
			_ = e.store.UpdateNode(ctx, current)
		}
		unlock()
	}
}

func (e *Engine) isFastTrackReady(node *domain.Node) bool {
	if !e.agentCfg.FastTrack {
		return false
	}
	url, _ := node.DriverInternalInfo["agent_url"].(string)
	hbStr, _ := node.DriverInternalInfo["agent_last_heartbeat"].(string)
	if url == "" || hbStr == "" {
		return false
	}
	hb, err := time.Parse(time.RFC3339, hbStr)
	if err != nil {
		return false
	}
	return time.Since(hb) <= e.agentCfg.HeartbeatTimeout
}

func (e *Engine) canAgentLookup(node *domain.Node) bool {
	switch node.ProvisionState {
	case domain.StateInspecting, domain.StateInspectWait,
		domain.StateCleaning, domain.StateCleanWait,
		domain.StateDeploying, domain.StateWaitCallback,
		domain.StateServicing, domain.StateServiceWait:
		return true
	case domain.StateManageable, domain.StateAvailable:
		return e.agentCfg.FastTrack
	default:
		return false
	}
}

func (e *Engine) findNodeForAgent(ctx context.Context, nodeUUID string, macs []string, bmcAddr string) (*domain.Node, error) {
	if nodeUUID != "" {
		if n, err := e.store.GetNode(ctx, nodeUUID); err == nil {
			return n, nil
		}
	}
	if len(macs) > 0 {
		macSet := make(map[string]bool, len(macs))
		for _, m := range macs {
			macSet[strings.ToLower(strings.TrimSpace(m))] = true
		}
		ports, err := e.store.ListPorts(ctx, "")
		if err == nil {
			for _, p := range ports {
				if macSet[strings.ToLower(p.Address)] {
					return e.store.GetNode(ctx, p.NodeUUID)
				}
			}
		}
	}
	if bmcAddr != "" {
		nodes, err := e.store.ListNodes(ctx, store.NodeFilter{})
		if err == nil {
			for _, n := range nodes {
				if addr, ok := n.DriverInfo["redfish_address"].(string); ok && strings.Contains(addr, bmcAddr) {
					return n, nil
				}
			}
		}
	}
	return nil, domain.NotFound("no node matched agent lookup (uuid=%q macs=%v)", nodeUUID, macs)
}

func (e *Engine) ensurePortsForMACs(ctx context.Context, nodeUUID string, macs []string, source string) {
	if len(macs) == 0 {
		return
	}
	existingPorts, _ := e.store.ListPorts(ctx, nodeUUID)
	knownMACs := make(map[string]bool, len(existingPorts))
	for _, p := range existingPorts {
		knownMACs[strings.ToLower(p.Address)] = true
	}
	for _, mac := range macs {
		lower := strings.ToLower(strings.TrimSpace(mac))
		if lower == "" || knownMACs[lower] {
			continue
		}
		_ = e.store.CreatePort(ctx, &domain.Port{
			UUID:                newEngineUUID(),
			NodeUUID:            nodeUUID,
			Address:             lower,
			PXEEnabled:          false,
			LocalLinkConnection: map[string]any{},
			Extra:               map[string]any{"discovered_by": source},
			CreatedAt:           time.Now().UTC(),
		})
		knownMACs[lower] = true
	}
}

func extractMACsFromInventory(inv map[string]any) []string {
	var out []string
	switch ifaces := inv["interfaces"].(type) {
	case []any:
		out = make([]string, 0, len(ifaces))
		for _, raw := range ifaces {
			if m, ok := raw.(map[string]any); ok {
				if mac, ok := m["mac_address"].(string); ok && strings.TrimSpace(mac) != "" {
					out = append(out, strings.ToLower(strings.TrimSpace(mac)))
				}
			}
		}
	case []map[string]any:
		out = make([]string, 0, len(ifaces))
		for _, m := range ifaces {
			if mac, ok := m["mac_address"].(string); ok && strings.TrimSpace(mac) != "" {
				out = append(out, strings.ToLower(strings.TrimSpace(mac)))
			}
		}
	}
	return out
}

func numericToInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
	}
	return 0, false
}

func populateNodePropertiesFromInventory(node *domain.Node, inv map[string]any) {
	if node.Properties == nil {
		node.Properties = map[string]any{}
	}
	if cpu, ok := inv["cpu"].(map[string]any); ok {
		if c, ok := numericToInt64(cpu["count"]); ok && c > 0 {
			node.Properties["cpus"] = c
		}
		if arch, ok := cpu["architecture"].(string); ok && arch != "" {
			node.Properties["cpu_arch"] = arch
		}
	}
	if mem, ok := inv["memory"].(map[string]any); ok {
		if mb, ok := numericToInt64(mem["physical_mb"]); ok && mb > 0 {
			node.Properties["memory_mb"] = mb
		}
	}
	var maxBytes int64
	switch disks := inv["disks"].(type) {
	case []any:
		for _, raw := range disks {
			if d, ok := raw.(map[string]any); ok {
				if sz, ok := numericToInt64(d["size"]); ok && sz > maxBytes {
					maxBytes = sz
				}
			}
		}
	case []map[string]any:
		for _, d := range disks {
			if sz, ok := numericToInt64(d["size"]); ok && sz > maxBytes {
				maxBytes = sz
			}
		}
	}
	if maxBytes > 0 {
		node.Properties["local_gb"] = maxBytes / (1024 * 1024 * 1024)
	}
}

func extractStoredSteps(raw any) []domain.Step {
	if raw == nil {
		return nil
	}
	if steps, ok := raw.([]domain.Step); ok {
		return steps
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []domain.Step
	_ = json.Unmarshal(b, &out)
	return out
}

func newAgentToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func newEngineUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
