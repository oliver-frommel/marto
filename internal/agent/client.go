package agent

import "context"

// LookupRequest is sent by IPA (or a future Go agent) to POST /v1/lookup.
type LookupRequest struct {
	Addresses []string `json:"addresses"`
	NodeUUID  string   `json:"node_uuid,omitempty"`
}

// LookupResponse returns the matched node identity and auth token to the ramdisk.
type LookupResponse struct {
	Node   map[string]any `json:"node"`
	Config map[string]any `json:"config"`
}

// HeartbeatRequest is sent by IPA to POST /v1/heartbeat/{uuid}.
type HeartbeatRequest struct {
	CallbackURL          string `json:"callback_url"`
	AgentToken           string `json:"agent_token"`
	AgentVersion         string `json:"agent_version,omitempty"`
	AgentVerifyCA        string `json:"agent_verify_ca,omitempty"`
	AgentStatus          string `json:"agent_status,omitempty"`
	AgentStatusMessage   string `json:"agent_status_message,omitempty"`
}

// CommandResult represents an async command executed on the in-band ramdisk agent.
type CommandResult struct {
	ID            string         `json:"id"`
	CommandName   string         `json:"command_name"`
	CommandStatus string         `json:"command_status"` // "RUNNING", "SUCCEEDED", "FAILED"
	CommandResult map[string]any `json:"command_result,omitempty"`
	CommandError  any            `json:"command_error,omitempty"`
}

// Client decouples the core provisioning engine from the ramdisk implementation.
// Phase 3 implements this against upstream IPA (:9999/v1/commands);
// Phase 5 can swap in a native Go ramdisk agent behind this same interface.
type Client interface {
	ExecuteCommand(ctx context.Context, callbackURL, token, name string, params map[string]any) (*CommandResult, error)
	ListCommands(ctx context.Context, callbackURL, token string) ([]CommandResult, error)
	GetCleanSteps(ctx context.Context, callbackURL, token string) ([]map[string]any, error)
	GetDeploySteps(ctx context.Context, callbackURL, token string) ([]map[string]any, error)
}
