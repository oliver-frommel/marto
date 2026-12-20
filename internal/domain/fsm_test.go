package domain

import (
	"errors"
	"testing"
)

func TestNextProvisionTransition(t *testing.T) {
	tests := []struct {
		name       string
		current    ProvisionState
		verb       ProvisionVerb
		wantNext   ProvisionState
		wantTarget ProvisionState
		wantErr    bool
	}{
		{"enroll to manage", StateEnroll, VerbManage, StateVerifying, StateManageable, false},
		{"manageable to inspect", StateManageable, VerbInspect, StateInspecting, StateManageable, false},
		{"manageable to provide", StateManageable, VerbProvide, StateCleaning, StateAvailable, false},
		{"manageable to clean", StateManageable, VerbClean, StateCleaning, StateManageable, false},
		{"available to active", StateAvailable, VerbActive, StateDeploying, StateActive, false},
		{"wait callback abort (1.110)", StateWaitCallback, VerbAbort, StateDeployFailed, "", false},
		{"active to service", StateActive, VerbService, StateServicing, StateActive, false},
		{"active to deleted", StateActive, VerbDeleted, StateDeleting, StateAvailable, false},
		{"service wait abort", StateServiceWait, VerbAbort, StateServiceFailed, "", false},
		{"enroll cannot deploy directly", StateEnroll, VerbActive, "", "", true},
		{"available cannot clean directly", StateAvailable, VerbClean, "", "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NextProvisionTransition(tc.current, tc.verb)
			if tc.wantErr {
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("expected ErrConflict, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.NextState != tc.wantNext || got.TargetState != tc.wantTarget {
				t.Fatalf("got (%q, %q), want (%q, %q)", got.NextState, got.TargetState, tc.wantNext, tc.wantTarget)
			}
		})
	}
}

func TestCanDeleteNode(t *testing.T) {
	if err := CanDeleteNode(&Node{UUID: "1", ProvisionState: StateAvailable}); err != nil {
		t.Fatalf("expected available node to be deletable, got %v", err)
	}
	if err := CanDeleteNode(&Node{UUID: "1", ProvisionState: StateActive}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected active non-maintenance node to fail delete, got %v", err)
	}
	if err := CanDeleteNode(&Node{UUID: "1", ProvisionState: StateActive, Maintenance: true}); err != nil {
		t.Fatalf("expected active maintenance node to be deletable, got %v", err)
	}
}
