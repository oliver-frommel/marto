package ramdisk

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/oliver-frommel/marto/internal/agent"
)

// Config configures the native Go ramdisk agent (marto-agent).
type Config struct {
	APIURL           string            // marto control plane base URL (e.g. https://marto:6385)
	CallbackURL      string            // This ramdisk's reachable URL (e.g. http://<node-ip>:9999)
	NodeUUID         string            // Optional pre-populated node UUID (from marto-node-uuid / config.json)
	SysRoot          string            // Default "/" (override in unit tests)
	DeviceOverride   string            // Optional block device path override for tests
	InspectOnStartup bool              // POST /v1/continue_inspection on boot
	DryRunCmds       bool              // Skip OS execs (efibootmgr/partprobe/blkdiscard) in tests
	HTTPClient       *http.Client      // Optional HTTP client for control-plane & image downloads
	Logger           *slog.Logger
}

// Agent is the native Go ramdisk agent replacing upstream Ironic Python Agent (IPA).
// It is wire-compatible with marto's /v1/lookup, /v1/heartbeat/{uuid},
// /v1/continue_inspection, and :9999/v1/commands endpoints.
type Agent struct {
	cfg       Config
	collector *Collector
	diskOps   *DiskOps
	httpCli   *http.Client
	logger    *slog.Logger

	mu            sync.Mutex
	nodeUUID      string
	agentToken    string
	heartbeatSec  int
	selectedDisk  string
	commands      []agent.CommandResult
	cmdSeq        int
	handler       http.Handler
}

func NewAgent(cfg Config) *Agent {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	diskOps := NewDiskOps(cfg.HTTPClient)
	diskOps.DryRunCmds = cfg.DryRunCmds

	a := &Agent{
		cfg:          cfg,
		collector:    NewCollector(cfg.SysRoot),
		diskOps:      diskOps,
		httpCli:      cfg.HTTPClient,
		logger:       cfg.Logger,
		nodeUUID:     cfg.NodeUUID,
		heartbeatSec: 60,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/commands", a.handleListCommands)
	mux.HandleFunc("POST /v1/commands", a.handleExecuteCommand)
	a.handler = mux
	return a
}

// Handler returns the IPA-compatible :9999 HTTP handler.
func (a *Agent) Handler() http.Handler { return a.handler }

// NodeUUID returns the node UUID resolved via /v1/lookup.
func (a *Agent) NodeUUID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.nodeUUID
}

// AgentToken returns the per-boot token issued during /v1/lookup.
func (a *Agent) AgentToken() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.agentToken
}

// Inspect collects hardware inventory and submits it to POST /v1/continue_inspection.
func (a *Agent) Inspect(ctx context.Context) (string, error) {
	inv := a.collector.Collect()
	payload := map[string]any{
		"inventory":   inv,
		"plugin_data": map[string]any{"agent": "marto-agent"},
	}
	if uuid := a.NodeUUID(); uuid != "" {
		payload["node_uuid"] = uuid
	}
	var resp struct {
		UUID string `json:"uuid"`
	}
	if err := a.postControlPlane(ctx, "/v1/continue_inspection", payload, &resp); err != nil {
		return "", err
	}
	a.mu.Lock()
	if resp.UUID != "" {
		a.nodeUUID = resp.UUID
	}
	a.mu.Unlock()
	return resp.UUID, nil
}

// Lookup resolves node identity and agent_token from GET /v1/lookup.
func (a *Agent) Lookup(ctx context.Context) error {
	inv := a.collector.Collect()
	macs := make([]string, 0, len(inv.Interfaces))
	for _, ni := range inv.Interfaces {
		if ni.MACAddress != "" {
			macs = append(macs, ni.MACAddress)
		}
	}
	query := "/v1/lookup?addresses=" + strings.Join(macs, ",")
	if uuid := a.NodeUUID(); uuid != "" {
		query += "&node_uuid=" + uuid
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(a.cfg.APIURL, "/")+query, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.httpCli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("lookup returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var lr agent.LookupResponse
	if err := json.Unmarshal(body, &lr); err != nil {
		return err
	}

	a.mu.Lock()
	if u, ok := lr.Node["uuid"].(string); ok && u != "" {
		a.nodeUUID = u
	}
	if tok, ok := lr.Config["agent_token"].(string); ok && tok != "" {
		a.agentToken = tok
	}
	if hb, ok := lr.Config["heartbeat_timeout"].(float64); ok && hb > 0 {
		a.heartbeatSec = int(hb)
	}
	a.mu.Unlock()
	return nil
}

// Heartbeat sends a single POST /v1/heartbeat/{uuid} to the marto control plane.
func (a *Agent) Heartbeat(ctx context.Context) error {
	a.mu.Lock()
	uuid := a.nodeUUID
	tok := a.agentToken
	a.mu.Unlock()
	if uuid == "" {
		return fmt.Errorf("cannot heartbeat before lookup")
	}
	return a.postControlPlane(ctx, "/v1/heartbeat/"+uuid, agent.HeartbeatRequest{
		CallbackURL:  a.cfg.CallbackURL,
		AgentToken:   tok,
		AgentVersion: "marto-agent/0.1",
		AgentStatus:  "start",
	}, nil)
}

// RunHeartbeatLoop runs the jittered IPA heartbeat loop (0.3-0.6 * heartbeat_timeout) until ctx cancels.
func (a *Agent) RunHeartbeatLoop(ctx context.Context) error {
	for {
		if err := a.Heartbeat(ctx); err != nil {
			a.logger.Warn("heartbeat failed", "err", err)
		}
		a.mu.Lock()
		baseSec := float64(a.heartbeatSec)
		a.mu.Unlock()
		if baseSec <= 0 {
			baseSec = 60
		}
		jitter := 0.3 + rand.Float64()*0.3
		wait := time.Duration(baseSec*jitter) * time.Second
		if wait < time.Second {
			wait = time.Second
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (a *Agent) postControlPlane(ctx context.Context, path string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.cfg.APIURL, "/")+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := a.httpCli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("POST %s returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (a *Agent) checkToken(r *http.Request) bool {
	a.mu.Lock()
	expected := a.agentToken
	a.mu.Unlock()
	if expected == "" {
		return true
	}
	got := r.URL.Query().Get("agent_token")
	if got == "" {
		got = r.Header.Get("X-Agent-Token")
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(got)) == 1
}

func (a *Agent) handleListCommands(w http.ResponseWriter, r *http.Request) {
	if !a.checkToken(r) {
		http.Error(w, "invalid agent_token", http.StatusUnauthorized)
		return
	}
	a.mu.Lock()
	cp := make([]agent.CommandResult, len(a.commands))
	copy(cp, a.commands)
	a.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"commands": cp})
}

func (a *Agent) handleExecuteCommand(w http.ResponseWriter, r *http.Request) {
	if !a.checkToken(r) {
		http.Error(w, "invalid agent_token", http.StatusUnauthorized)
		return
	}
	var req struct {
		Name   string         `json:"name"`
		Params map[string]any `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid command JSON", http.StatusBadRequest)
		return
	}

	a.mu.Lock()
	a.cmdSeq++
	cmdID := fmt.Sprintf("marto-cmd-%d", a.cmdSeq)
	a.mu.Unlock()

	result, cmdErr := a.dispatchCommand(r.Context(), req.Name, req.Params)
	cr := agent.CommandResult{
		ID:            cmdID,
		CommandName:   req.Name,
		CommandStatus: "SUCCEEDED",
		CommandResult: result,
	}
	if cmdErr != nil {
		cr.CommandStatus = "FAILED"
		cr.CommandError = cmdErr.Error()
	}

	a.mu.Lock()
	a.commands = append(a.commands, cr)
	a.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(cr)
}

func (a *Agent) dispatchCommand(ctx context.Context, name string, params map[string]any) (map[string]any, error) {
	switch name {
	case "clean.get_clean_steps":
		return map[string]any{
			"clean_steps": []map[string]any{
				{"interface": "deploy", "step": "erase_devices_metadata", "priority": 99},
				{"interface": "deploy", "step": "erase_devices", "priority": 10},
			},
		}, nil

	case "deploy.get_deploy_steps":
		return map[string]any{
			"deploy_steps": []map[string]any{
				{"interface": "deploy", "step": "write_image", "priority": 80},
				{"interface": "deploy", "step": "install_bootloader", "priority": 60},
			},
		}, nil

	case "clean.erase_devices_metadata":
		for _, path := range a.targetDiskPaths() {
			if err := a.diskOps.EraseDeviceMetadata(path); err != nil {
				return nil, err
			}
		}
		return map[string]any{"erased": len(a.targetDiskPaths())}, nil

	case "clean.erase_devices":
		for _, path := range a.targetDiskPaths() {
			if err := a.diskOps.EraseDevice(ctx, path); err != nil {
				return nil, err
			}
		}
		return map[string]any{"erased": len(a.targetDiskPaths())}, nil

	case "standby.prepare_image":
		imageInfo, _ := params["image_info"].(map[string]any)
		var hints map[string]any
		if h, ok := imageInfo["root_device_hints"].(map[string]any); ok {
			hints = h
		}
		devPath, err := a.resolveRootDisk(hints)
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		a.selectedDisk = devPath
		a.mu.Unlock()
		return map[string]any{"root_device": devPath}, nil

	case "deploy.write_image":
		imageInfo, _ := params["image_info"].(map[string]any)
		imageURL := firstImageURL(imageInfo)
		if imageURL == "" {
			return nil, fmt.Errorf("deploy.write_image missing image_info.urls")
		}
		checksum, _ := imageInfo["os_hash_value"].(string)
		if checksum == "" {
			checksum, _ = imageInfo["checksum"].(string)
		}
		algo, _ := imageInfo["os_hash_algo"].(string)

		a.mu.Lock()
		devPath := a.selectedDisk
		a.mu.Unlock()
		if devPath == "" {
			var err error
			devPath, err = a.resolveRootDisk(nil)
			if err != nil {
				return nil, err
			}
		}

		written, err := a.diskOps.StreamImageToDevice(ctx, imageURL, checksum, algo, devPath)
		if err != nil {
			return nil, err
		}
		if cdURL, ok := params["configdrive"].(string); ok && cdURL != "" {
			if err := a.diskOps.WriteConfigDrive(ctx, cdURL, devPath); err != nil {
				return nil, err
			}
		}
		return map[string]any{"root_device": devPath, "bytes_written": written}, nil

	case "deploy.install_bootloader":
		bootMode, _ := params["boot_mode"].(string)
		a.mu.Lock()
		devPath := a.selectedDisk
		a.mu.Unlock()
		if err := a.diskOps.InstallBootloader(ctx, devPath, bootMode); err != nil {
			return nil, err
		}
		return map[string]any{"boot_mode": bootMode}, nil

	case "standby.power_off":
		return map[string]any{"power_off": true}, nil

	default:
		return nil, fmt.Errorf("unsupported command %q", name)
	}
}

func (a *Agent) targetDiskPaths() []string {
	if a.cfg.DeviceOverride != "" {
		return []string{a.cfg.DeviceOverride}
	}
	disks := a.collector.collectDisks()
	out := make([]string, 0, len(disks))
	for _, d := range disks {
		out = append(out, d.Name)
	}
	return out
}

func (a *Agent) resolveRootDisk(hints map[string]any) (string, error) {
	if a.cfg.DeviceOverride != "" {
		return a.cfg.DeviceOverride, nil
	}
	d, err := SelectRootDevice(a.collector.collectDisks(), hints)
	if err != nil {
		return "", err
	}
	return d.Name, nil
}

func firstImageURL(imageInfo map[string]any) string {
	if imageInfo == nil {
		return ""
	}
	switch urls := imageInfo["urls"].(type) {
	case []any:
		if len(urls) > 0 {
			if s, ok := urls[0].(string); ok {
				return s
			}
		}
	case []string:
		if len(urls) > 0 {
			return urls[0]
		}
	}
	return ""
}
