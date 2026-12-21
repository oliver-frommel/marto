package engine

import (
	"context"

	"github.com/sarcastic-metal/sarcastic/internal/domain"
)

// ProvisionTask is a durable workflow payload representing a node FSM transition.
type ProvisionTask struct {
	NodeUUID    string                `json:"node_uuid"`
	Verb        domain.ProvisionVerb  `json:"verb"`
	NextState   domain.ProvisionState `json:"next_state"`
	TargetState domain.ProvisionState `json:"target_state"`
}

// AgentWorkflowTask is a durable workflow payload triggered when an IPA heartbeat arrives.
type AgentWorkflowTask struct {
	NodeUUID      string                `json:"node_uuid"`
	ExpectedState domain.ProvisionState `json:"expected_state"`
}

// Dispatcher abstracts asynchronous workflow execution so the Engine can run
// either in-process goroutines (memory/unit tests) or durable River workflows
// backed by SQLite (riversqlite) or PostgreSQL HA (riverdatabasesql / riverpgxv5).
type Dispatcher interface {
	EnqueueProvision(ctx context.Context, task ProvisionTask) error
	EnqueueAgentWorkflow(ctx context.Context, task AgentWorkflowTask) error
	CancelNode(ctx context.Context, nodeUUID string) error
}
