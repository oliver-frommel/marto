package ironic

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/sarcastic-metal/sarcastic/internal/agent"
	"github.com/sarcastic-metal/sarcastic/internal/domain"
	"github.com/sarcastic-metal/sarcastic/internal/engine"
)

// handleLookup handles GET /v1/lookup?addresses=...&node_uuid=... and POST /v1/lookup
// sent by Ironic Python Agent (IPA) when a bare-metal host boots into the ramdisk.
func (s *Server) handleLookup(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}

	var req agent.LookupRequest
	if r.Method == http.MethodPost {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	if qUUID := strings.TrimSpace(r.URL.Query().Get("node_uuid")); qUUID != "" {
		req.NodeUUID = qUUID
	}
	if qAddrs := strings.TrimSpace(r.URL.Query().Get("addresses")); qAddrs != "" {
		for _, a := range strings.Split(qAddrs, ",") {
			if trimmed := strings.TrimSpace(a); trimmed != "" {
				req.Addresses = append(req.Addresses, trimmed)
			}
		}
	}

	if req.NodeUUID == "" && len(req.Addresses) == 0 {
		s.writeError(w, domain.BadRequest("lookup requires node_uuid or addresses"))
		return
	}

	resp, err := s.engine.LookupNode(r.Context(), req)
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// handleHeartbeat handles POST /v1/heartbeat/{uuid} sent periodically by IPA.
func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}

	var req agent.HeartbeatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, domain.BadRequest("invalid heartbeat payload: %v", err))
		return
	}
	if req.AgentToken == "" {
		req.AgentToken = r.Header.Get("X-Agent-Token")
	}

	if err := s.engine.HandleHeartbeat(r.Context(), r.PathValue("id"), req); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// handleContinueInspection handles POST /v1/continue_inspection for built-in in-band inspection.
func (s *Server) handleContinueInspection(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}

	var raw map[string]any
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		s.writeError(w, domain.BadRequest("invalid continue_inspection payload: %v", err))
		return
	}

	var req engine.ContinueInspectionRequest
	if v, ok := raw["node_uuid"].(string); ok {
		req.NodeUUID = v
	}
	if v, ok := raw["bmc_address"].(string); ok {
		req.BMCAddress = v
	}
	if inv, ok := raw["inventory"].(map[string]any); ok {
		req.Inventory = inv
	} else {
		// Support IPA versions sending inventory fields directly at top level.
		req.Inventory = raw
	}
	if pd, ok := raw["plugin_data"].(map[string]any); ok {
		req.PluginData = pd
	}
	if req.BMCAddress == "" {
		if bmcAddr, ok := req.Inventory["bmc_address"].(string); ok {
			req.BMCAddress = bmcAddr
		}
	}

	nodeUUID, err := s.engine.ContinueInspection(r.Context(), req)
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"uuid": nodeUUID})
}
