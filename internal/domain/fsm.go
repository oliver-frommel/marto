package domain

import "fmt"

// Transition describes the immediate transitional state and target stable state
// resulting from applying a ProvisionVerb to a current ProvisionState.
type Transition struct {
	NextState   ProvisionState
	TargetState ProvisionState
}

// provisionTransitions encodes the OpenStack Ironic provision state machine
// subset required by Metal3 BMO (including inspect, clean, deploy, undeploy,
// service, adopt, and abort).
var provisionTransitions = map[ProvisionState]map[ProvisionVerb]Transition{
	StateEnroll: {
		VerbManage: {NextState: StateVerifying, TargetState: StateManageable},
	},
	StateManageable: {
		VerbProvide: {NextState: StateCleaning, TargetState: StateAvailable},
		VerbInspect: {NextState: StateInspecting, TargetState: StateManageable},
		VerbClean:   {NextState: StateCleaning, TargetState: StateManageable},
		VerbAdopt:   {NextState: StateAdopting, TargetState: StateActive},
	},
	StateInspectFailed: {
		VerbManage:  {NextState: StateManageable, TargetState: ""},
		VerbInspect: {NextState: StateInspecting, TargetState: StateManageable},
	},
	StateInspectWait: {
		VerbAbort: {NextState: StateInspectFailed, TargetState: ""},
	},
	StateCleanFailed: {
		VerbManage: {NextState: StateManageable, TargetState: ""},
	},
	StateCleanWait: {
		VerbAbort: {NextState: StateCleanFailed, TargetState: ""},
	},
	StateAvailable: {
		VerbManage: {NextState: StateManageable, TargetState: ""},
		VerbActive: {NextState: StateDeploying, TargetState: StateActive},
	},
	StateWaitCallback: {
		VerbDeleted: {NextState: StateDeleting, TargetState: StateAvailable},
		VerbAbort:   {NextState: StateDeployFailed, TargetState: ""},
	},
	StateDeployFailed: {
		VerbActive:  {NextState: StateDeploying, TargetState: StateActive},
		VerbDeleted: {NextState: StateDeleting, TargetState: StateAvailable},
	},
	StateActive: {
		VerbDeleted: {NextState: StateDeleting, TargetState: StateAvailable},
		VerbService: {NextState: StateServicing, TargetState: StateActive},
	},
	StateError: {
		VerbDeleted: {NextState: StateDeleting, TargetState: StateAvailable},
	},
	StateAdoptFailed: {
		VerbManage: {NextState: StateManageable, TargetState: ""},
		VerbAdopt:  {NextState: StateAdopting, TargetState: StateActive},
	},
	StateServiceWait: {
		VerbAbort: {NextState: StateServiceFailed, TargetState: ""},
	},
	StateServiceFailed: {
		VerbActive:  {NextState: StateActive, TargetState: ""},
		VerbService: {NextState: StateServicing, TargetState: StateActive},
		VerbDeleted: {NextState: StateDeleting, TargetState: StateAvailable},
	},
}

// NextProvisionTransition validates and resolves a requested provision verb.
func NextProvisionTransition(current ProvisionState, verb ProvisionVerb) (Transition, error) {
	verbs, ok := provisionTransitions[current]
	if !ok {
		return Transition{}, Conflict("cannot apply provision verb %q from state %q", verb, current)
	}
	tr, ok := verbs[verb]
	if !ok {
		return Transition{}, Conflict("provision verb %q is not allowed in state %q", verb, current)
	}
	return tr, nil
}

// CanDeleteNode returns an error if a node cannot be deleted in its current state.
// Mirrors Ironic's rule: active/deploying/cleaning/deleting nodes must be in maintenance
// or returned to enroll/manageable/available before deletion.
func CanDeleteNode(n *Node) error {
	if n.Maintenance {
		return nil
	}
	switch n.ProvisionState {
	case StateEnroll, StateManageable, StateAvailable:
		return nil
	default:
		return Conflict("cannot delete node %s in provision state %q without maintenance mode", n.UUID, n.ProvisionState)
	}
}

// ValidateDriver checks whether the node's driver is supported by sarcastic.
func ValidateDriver(driver string) error {
	switch driver {
	case "redfish", "idrac", "idrac-redfish", "redfish-virtualmedia":
		return nil
	default:
		return BadRequest("unsupported driver %q: sarcastic supports Redfish drivers (redfish, idrac, idrac-redfish, redfish-virtualmedia)", driver)
	}
}

// FormatStateTransition is a helper for structured logs.
func FormatStateTransition(from ProvisionState, verb ProvisionVerb, tr Transition) string {
	return fmt.Sprintf("%s --(%s)--> %s (target: %s)", from, verb, tr.NextState, tr.TargetState)
}
