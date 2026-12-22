package ironic

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/domain"
	"github.com/oliver-frommel/marto/internal/engine"
	"github.com/oliver-frommel/marto/internal/store"
	"github.com/oliver-frommel/marto/internal/telemetry"
)

// Config configures the Ironic v1 HTTP API adapter.
type Config struct {
	MinVersion     Microversion
	MaxVersion     Microversion
	BasicAuthUser  string
	BasicAuthPass  string
	MediaHandler   http.Handler
	ReadinessCheck func(context.Context) error
	Metrics        *telemetry.Metrics
	Logger         *slog.Logger
}

// Server serves the OpenStack Ironic v1 REST API surface required by Metal3 BMO.
type Server struct {
	store          store.Store
	engine         *engine.Engine
	metrics        *telemetry.Metrics
	readinessCheck func(context.Context) error
	minVersion     Microversion
	maxVersion     Microversion
	authUser       string
	authPass       string
	logger         *slog.Logger
	handler        http.Handler
}

func NewServer(st store.Store, eng *engine.Engine, cfg Config) *Server {
	if cfg.MinVersion.Major == 0 {
		cfg.MinVersion = Microversion{Major: DefaultMinMicroversionMajor, Minor: DefaultMinMicroversionMinor}
	}
	if cfg.MaxVersion.Major == 0 {
		cfg.MaxVersion = Microversion{Major: DefaultMaxMicroversionMajor, Minor: DefaultMaxMicroversionMinor}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Metrics == nil {
		cfg.Metrics = telemetry.NewMetrics()
	}

	s := &Server{
		store:          st,
		engine:         eng,
		metrics:        cfg.Metrics,
		readinessCheck: cfg.ReadinessCheck,
		minVersion:     cfg.MinVersion,
		maxVersion:     cfg.MaxVersion,
		authUser:       cfg.BasicAuthUser,
		authPass:       cfg.BasicAuthPass,
		logger:         cfg.Logger,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("GET /metrics", s.metrics.Handler())
	if cfg.MediaHandler != nil {
		mux.Handle("/media/", http.StripPrefix("/media/", cfg.MediaHandler))
	}
	mux.HandleFunc("GET /{$}", s.handleRootVersions)
	mux.HandleFunc("GET /v1", s.handleV1Discovery)
	mux.HandleFunc("GET /v1/{$}", s.handleV1Discovery)

	// Drivers & Conductors discovery (BMO readiness / capability queries)
	mux.HandleFunc("GET /v1/drivers", s.handleListDrivers)
	mux.HandleFunc("GET /v1/drivers/{name}", s.handleGetDriver)
	mux.HandleFunc("GET /v1/drivers/{name}/properties", s.handleGetDriverProperties)
	mux.HandleFunc("GET /v1/conductors", s.handleListConductors)
	mux.HandleFunc("GET /v1/conductors/{hostname}", s.handleGetConductor)

	// Nodes CRUD & operations
	mux.HandleFunc("GET /v1/nodes", s.handleListNodes(false))
	mux.HandleFunc("GET /v1/nodes/detail", s.handleListNodes(true))
	mux.HandleFunc("POST /v1/nodes", s.handleCreateNode)
	mux.HandleFunc("GET /v1/nodes/{id}", s.handleGetNode)
	mux.HandleFunc("PATCH /v1/nodes/{id}", s.handlePatchNode)
	mux.HandleFunc("DELETE /v1/nodes/{id}", s.handleDeleteNode)
	mux.HandleFunc("GET /v1/nodes/{id}/validate", s.handleValidateNode)
	mux.HandleFunc("PUT /v1/nodes/{id}/maintenance", s.handleSetMaintenance)
	mux.HandleFunc("DELETE /v1/nodes/{id}/maintenance", s.handleClearMaintenance)

	// Power, Provisioning, Boot, BootMode, SecureBoot & RAID states
	mux.HandleFunc("GET /v1/nodes/{id}/states", s.handleGetNodeStates)
	mux.HandleFunc("PUT /v1/nodes/{id}/states/power", s.handleSetPowerState)
	mux.HandleFunc("PUT /v1/nodes/{id}/states/provision", s.handleSetProvisionState)
	mux.HandleFunc("PUT /v1/nodes/{id}/states/boot_mode", s.handleSetBootMode)
	mux.HandleFunc("PUT /v1/nodes/{id}/states/secure_boot", s.handleSetSecureBoot)
	mux.HandleFunc("PUT /v1/nodes/{id}/states/raid", s.handleSetRAIDConfig)
	mux.HandleFunc("GET /v1/nodes/{id}/boot_device", s.handleGetBootDevice)
	mux.HandleFunc("PUT /v1/nodes/{id}/boot_device", s.handleSetBootDevice)
	mux.HandleFunc("GET /v1/nodes/{id}/management/boot_device", s.handleGetBootDevice)
	mux.HandleFunc("PUT /v1/nodes/{id}/management/boot_device", s.handleSetBootDevice)
	mux.HandleFunc("GET /v1/nodes/{id}/management/boot_device/supported", s.handleSupportedBootDevices)
	mux.HandleFunc("GET /v1/nodes/{id}/vifs", s.handleListVIFs)

	// Virtual Media (microversions 1.89 / 1.93)
	mux.HandleFunc("GET /v1/nodes/{id}/vmedia", s.handleListVirtualMedia)
	mux.HandleFunc("POST /v1/nodes/{id}/vmedia", s.handleAttachVirtualMedia)
	mux.HandleFunc("DELETE /v1/nodes/{id}/vmedia", s.handleDetachVirtualMedia)

	// Inspection Inventory, BIOS (HostFirmwareSettings) & Firmware (HostFirmwareComponents)
	mux.HandleFunc("GET /v1/nodes/{id}/inventory", s.handleGetInventory)
	mux.HandleFunc("GET /v1/nodes/{id}/bios", s.handleListBIOSSettings)
	mux.HandleFunc("GET /v1/nodes/{id}/bios/{setting}", s.handleGetBIOSSetting)
	mux.HandleFunc("GET /v1/nodes/{id}/firmware", s.handleListFirmwareComponents)

	// Ports CRUD
	mux.HandleFunc("GET /v1/ports", s.handleListPorts)
	mux.HandleFunc("GET /v1/ports/detail", s.handleListPorts)
	mux.HandleFunc("POST /v1/ports", s.handleCreatePort)
	mux.HandleFunc("GET /v1/ports/{id}", s.handleGetPort)
	mux.HandleFunc("PATCH /v1/ports/{id}", s.handlePatchPort)
	mux.HandleFunc("DELETE /v1/ports/{id}", s.handleDeletePort)
	mux.HandleFunc("GET /v1/nodes/{id}/ports", s.handleListNodePorts)
	mux.HandleFunc("GET /v1/nodes/{id}/ports/detail", s.handleListNodePorts)

	// IPA Ramdisk Callbacks (authenticated via per-boot agent_token rather than BMO Basic Auth)
	mux.HandleFunc("GET /v1/lookup", s.handleLookup)
	mux.HandleFunc("POST /v1/lookup", s.handleLookup)
	mux.HandleFunc("POST /v1/heartbeat/{id}", s.handleHeartbeat)
	mux.HandleFunc("POST /v1/continue_inspection", s.handleContinueInspection)

	s.handler = s.metricsMiddleware(s.recoverMiddleware(s.maxBodyMiddleware(s.basicAuthMiddleware(s.microversionMiddleware(mux)))))
	return s
}

const maxRequestBodyBytes = 16 << 20 // 16 MiB (accommodates configdrives & inspection payloads)

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("panic recovered in HTTP handler",
					"method", r.Method,
					"path", r.URL.Path,
					"panic", rec,
					"stack", string(debug.Stack()),
				)
				s.writeError(w, &domain.APIError{
					StatusCode: http.StatusInternalServerError,
					FaultCode:  "Server",
					Message:    "internal server error",
				})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) maxBodyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *Server) metricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.metrics.IncHTTPRequest(r.Method, r.URL.Path, rec.status)
		if (r.URL.Path == "/healthz" || r.URL.Path == "/readyz") && rec.status < 400 {
			return
		}
		attrs := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
		}
		if rec.status >= 400 {
			s.logger.Warn("http request", attrs...)
		} else {
			s.logger.Info("http request", attrs...)
		}
	})
}

func (s *Server) basicAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		isPublicDiscovery := (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			(p == "/" || p == "/v1" || p == "/v1/")
		if s.authUser == "" ||
			isPublicDiscovery ||
			p == "/healthz" ||
			p == "/readyz" ||
			p == "/metrics" ||
			strings.HasPrefix(p, "/media/") ||
			p == "/v1/lookup" ||
			strings.HasPrefix(p, "/v1/heartbeat/") ||
			p == "/v1/continue_inspection" {
			next.ServeHTTP(w, r)
			return
		}
		u, pass, ok := r.BasicAuth()
		userMatch := subtle.ConstantTimeCompare([]byte(u), []byte(s.authUser)) == 1
		passMatch := subtle.ConstantTimeCompare([]byte(pass), []byte(s.authPass)) == 1
		if !ok || !userMatch || !passMatch {
			w.Header().Set("WWW-Authenticate", `Basic realm="marto"`)
			s.writeError(w, &domain.APIError{
				StatusCode: http.StatusUnauthorized,
				FaultCode:  "Client",
				Message:    "Authentication required",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.readinessCheck != nil {
		if err := s.readinessCheck(r.Context()); err != nil {
			s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"status": "not ready",
				"reason": err.Error(),
			})
			return
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if fwd := r.Header.Get("X-Forwarded-Proto"); fwd != "" {
		scheme = fwd
	}
	host := r.Host
	if host == "" {
		host = "localhost:6385"
	}
	return scheme + "://" + host
}

func (s *Server) v1VersionObject(r *http.Request) map[string]any {
	base := s.baseURL(r)
	return map[string]any{
		"id":          "v1",
		"status":      "CURRENT",
		"min_version": s.minVersion.String(),
		"version":     s.maxVersion.String(),
		"links": []map[string]string{
			{"href": base + "/v1/", "rel": "self"},
		},
	}
}

func (s *Server) handleRootVersions(w http.ResponseWriter, r *http.Request) {
	v1 := s.v1VersionObject(r)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"name":            "OpenStack Ironic API (marto)",
		"description":     "marto is a Go bare-metal provisioning engine compatible with OpenStack Ironic v1 for Metal3.",
		"default_version": v1,
		"versions":        []any{v1},
	})
}

func (s *Server) handleV1Discovery(w http.ResponseWriter, r *http.Request) {
	base := s.baseURL(r)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"id":      "v1",
		"version": s.v1VersionObject(r),
		"links": []map[string]string{
			{"href": base + "/v1/", "rel": "self"},
		},
		"nodes": []map[string]string{
			{"href": base + "/v1/nodes", "rel": "self"},
			{"href": base + "/nodes", "rel": "bookmark"},
		},
		"ports": []map[string]string{
			{"href": base + "/v1/ports", "rel": "self"},
			{"href": base + "/ports", "rel": "bookmark"},
		},
		"drivers": []map[string]string{
			{"href": base + "/v1/drivers", "rel": "self"},
			{"href": base + "/drivers", "rel": "bookmark"},
		},
		"conductors": []map[string]string{
			{"href": base + "/v1/conductors", "rel": "self"},
			{"href": base + "/conductors", "rel": "bookmark"},
		},
	})
}

var supportedDrivers = []string{"redfish", "idrac", "idrac-redfish", "redfish-virtualmedia"}

func conductorHostname() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "marto"
}

func (s *Server) driverObject(r *http.Request, name string, detail bool) map[string]any {
	base := s.baseURL(r)
	host := conductorHostname()
	obj := map[string]any{
		"name":  name,
		"hosts": []string{host},
		"type":  "dynamic",
		"links": []map[string]string{
			{"href": base + "/v1/drivers/" + name, "rel": "self"},
			{"href": base + "/drivers/" + name, "rel": "bookmark"},
		},
		"properties": []map[string]string{
			{"href": base + "/v1/drivers/" + name + "/properties", "rel": "self"},
			{"href": base + "/drivers/" + name + "/properties", "rel": "bookmark"},
		},
	}
	if detail {
		obj["default_bios_interface"] = "redfish"
		obj["default_boot_interface"] = "redfish-virtual-media"
		obj["default_console_interface"] = "no-console"
		obj["default_deploy_interface"] = "direct"
		obj["default_firmware_interface"] = "redfish"
		obj["default_inspect_interface"] = "redfish"
		obj["default_management_interface"] = "redfish"
		obj["default_network_interface"] = "noop"
		obj["default_power_interface"] = "redfish"
		obj["default_raid_interface"] = "redfish"
		obj["default_rescue_interface"] = "no-rescue"
		obj["default_storage_interface"] = "noop"
		obj["default_vendor_interface"] = "redfish"
		obj["enabled_bios_interfaces"] = []string{"redfish", "no-bios"}
		obj["enabled_boot_interfaces"] = []string{"redfish-virtual-media", "idrac-redfish-virtual-media"}
		obj["enabled_console_interfaces"] = []string{"no-console"}
		obj["enabled_deploy_interfaces"] = []string{"direct", "ramdisk", "custom-agent"}
		obj["enabled_firmware_interfaces"] = []string{"redfish", "no-firmware"}
		obj["enabled_inspect_interfaces"] = []string{"redfish", "idrac-redfish", "agent", "no-inspect"}
		obj["enabled_management_interfaces"] = []string{"redfish"}
		obj["enabled_network_interfaces"] = []string{"noop", "flat"}
		obj["enabled_power_interfaces"] = []string{"redfish"}
		obj["enabled_raid_interfaces"] = []string{"redfish", "agent", "no-raid"}
		obj["enabled_rescue_interfaces"] = []string{"no-rescue"}
		obj["enabled_storage_interfaces"] = []string{"noop"}
		obj["enabled_vendor_interfaces"] = []string{"redfish", "no-vendor"}
	}
	return obj
}

func (s *Server) handleListDrivers(w http.ResponseWriter, r *http.Request) {
	detail := strings.EqualFold(r.URL.Query().Get("detail"), "true")
	list := make([]map[string]any, 0, len(supportedDrivers))
	for _, name := range supportedDrivers {
		list = append(list, s.driverObject(r, name, detail))
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"drivers": list})
}

func (s *Server) handleGetDriver(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := domain.ValidateDriver(name); err != nil {
		s.writeError(w, domain.NotFound("driver %q not found", name))
		return
	}
	s.writeJSON(w, http.StatusOK, s.driverObject(r, name, true))
}

func (s *Server) handleGetDriverProperties(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := domain.ValidateDriver(name); err != nil {
		s.writeError(w, domain.NotFound("driver %q not found", name))
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{
		"redfish_address":   "URL of the Redfish BMC endpoint. Required.",
		"redfish_system_id": "Path to the Redfish ComputerSystem resource. Optional.",
		"redfish_username":  "Username for Redfish BMC authentication. Required.",
		"redfish_password":  "Password for Redfish BMC authentication. Required.",
		"redfish_verify_ca": "Whether to verify TLS certificates on the BMC. Optional.",
	})
}

func (s *Server) conductorObject(r *http.Request, detail bool) map[string]any {
	base := s.baseURL(r)
	host := conductorHostname()
	obj := map[string]any{
		"hostname":        host,
		"conductor_group": "",
		"alive":           true,
		"links": []map[string]string{
			{"href": base + "/v1/conductors/" + host, "rel": "self"},
			{"href": base + "/conductors/" + host, "rel": "bookmark"},
		},
	}
	if detail {
		now := time.Now().UTC()
		obj["drivers"] = supportedDrivers
		obj["created_at"] = now
		obj["updated_at"] = now
	}
	return obj
}

func (s *Server) handleListConductors(w http.ResponseWriter, r *http.Request) {
	detail := strings.EqualFold(r.URL.Query().Get("detail"), "true")
	s.writeJSON(w, http.StatusOK, map[string]any{
		"conductors": []map[string]any{s.conductorObject(r, detail)},
	})
}

func (s *Server) handleGetConductor(w http.ResponseWriter, r *http.Request) {
	host := conductorHostname()
	if r.PathValue("hostname") != host {
		s.writeError(w, domain.NotFound("conductor %q not found", r.PathValue("hostname")))
		return
	}
	s.writeJSON(w, http.StatusOK, s.conductorObject(r, true))
}

func (s *Server) handleListNodes(detail bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		filter := store.NodeFilter{
			ProvisionState: domain.ProvisionState(q.Get("provision_state")),
			InstanceUUID:   q.Get("instance_uuid"),
			Marker:         q.Get("marker"),
		}
		if m := q.Get("maintenance"); m != "" {
			if b, err := strconv.ParseBool(m); err == nil {
				filter.Maintenance = &b
			}
		}
		if l := q.Get("limit"); l != "" {
			if n, err := strconv.Atoi(l); err == nil && n > 0 {
				filter.Limit = n
			}
		}

		nodes, err := s.store.ListNodes(r.Context(), filter)
		if err != nil {
			s.writeError(w, err)
			return
		}

		if detail || q.Get("detail") == "true" || q.Get("fields") != "" {
			s.writeJSON(w, http.StatusOK, map[string]any{"nodes": nodes})
			return
		}

		summaries := make([]map[string]any, 0, len(nodes))
		for _, n := range nodes {
			summaries = append(summaries, map[string]any{
				"uuid":            n.UUID,
				"name":            n.Name,
				"instance_uuid":   n.InstanceUUID,
				"power_state":     n.PowerState,
				"provision_state": n.ProvisionState,
				"maintenance":     n.Maintenance,
			})
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"nodes": summaries})
	}
}

func (s *Server) handleCreateNode(w http.ResponseWriter, r *http.Request) {
	var node domain.Node
	if err := json.NewDecoder(r.Body).Decode(&node); err != nil {
		s.writeError(w, domain.BadRequest("invalid JSON payload: %v", err))
		return
	}
	if node.Driver == "" {
		s.writeError(w, domain.BadRequest("driver is required"))
		return
	}
	if err := domain.ValidateDriver(node.Driver); err != nil {
		s.writeError(w, err)
		return
	}
	if node.UUID == "" {
		node.UUID = newUUIDv4()
	}
	if node.ProvisionState == "" {
		node.ProvisionState = domain.StateEnroll
	}
	ensureNodeMaps(&node)
	node.CreatedAt = time.Now().UTC()

	if err := s.store.CreateNode(r.Context(), &node); err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusCreated, &node)
}

func (s *Server) handleGetNode(w http.ResponseWriter, r *http.Request) {
	node, err := s.store.GetNode(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, node)
}

func (s *Server) handlePatchNode(w http.ResponseWriter, r *http.Request) {
	node, err := s.store.GetNode(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}

	var ops []PatchOp
	if err := json.NewDecoder(r.Body).Decode(&ops); err != nil {
		s.writeError(w, domain.BadRequest("invalid JSON patch payload: %v", err))
		return
	}
	if err := applyJSONPatch(node, ops); err != nil {
		s.writeError(w, err)
		return
	}
	if err := domain.ValidateDriver(node.Driver); err != nil {
		s.writeError(w, err)
		return
	}
	ensureNodeMaps(node)
	now := time.Now().UTC()
	node.UpdatedAt = &now

	if err := s.store.UpdateNode(r.Context(), node); err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, node)
}

func (s *Server) handleDeleteNode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	node, err := s.store.GetNode(r.Context(), id)
	if err != nil {
		s.writeError(w, err)
		return
	}
	if err := domain.CanDeleteNode(node); err != nil {
		s.writeError(w, err)
		return
	}
	if err := s.store.DeleteNode(r.Context(), node.UUID); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleValidateNode(w http.ResponseWriter, r *http.Request) {
	if s.engine != nil {
		res, err := s.engine.ValidateNode(r.Context(), r.PathValue("id"))
		if err != nil {
			s.writeError(w, err)
			return
		}
		s.writeJSON(w, http.StatusOK, res)
		return
	}
	node, err := s.store.GetNode(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	hasRedfishAddr := false
	if v, ok := node.DriverInfo["redfish_address"].(string); ok && strings.TrimSpace(v) != "" {
		hasRedfishAddr = true
	}
	powerRes := domain.ValidationResult{Result: hasRedfishAddr}
	if !hasRedfishAddr {
		powerRes.Reason = "missing driver_info.redfish_address"
	}
	s.writeJSON(w, http.StatusOK, map[string]domain.ValidationResult{
		"power":      powerRes,
		"management": powerRes,
		"boot":       powerRes,
		"deploy":     {Result: true},
		"inspect":    powerRes,
		"bios":       powerRes,
		"firmware":   powerRes,
		"raid":       powerRes,
	})
}

func (s *Server) handleSetMaintenance(w http.ResponseWriter, r *http.Request) {
	node, err := s.store.GetNode(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	var body struct {
		Reason *string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	node.Maintenance = true
	node.MaintenanceReason = body.Reason
	now := time.Now().UTC()
	node.UpdatedAt = &now

	if err := s.store.UpdateNode(r.Context(), node); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleClearMaintenance(w http.ResponseWriter, r *http.Request) {
	node, err := s.store.GetNode(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	node.Maintenance = false
	node.MaintenanceReason = nil
	now := time.Now().UTC()
	node.UpdatedAt = &now

	if err := s.store.UpdateNode(r.Context(), node); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleGetNodeStates(w http.ResponseWriter, r *http.Request) {
	node, err := s.store.GetNode(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"power_state":            node.PowerState,
		"target_power_state":     node.TargetPowerState,
		"provision_state":        node.ProvisionState,
		"target_provision_state": node.TargetProvisionState,
		"last_error":             node.LastError,
		"console_enabled":        false,
		"raid_config":            node.RAIDConfig,
		"boot_mode":              node.BootMode,
		"secure_boot":            node.SecureBoot,
	})
}

func (s *Server) handleSetBootMode(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}
	var body struct {
		Target string `json:"target"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.writeError(w, domain.BadRequest("invalid JSON payload: %v", err))
		return
	}
	if err := s.engine.SetBootMode(r.Context(), r.PathValue("id"), body.Target); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleSetSecureBoot(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}
	var body struct {
		Target bool `json:"target"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.writeError(w, domain.BadRequest("invalid JSON payload: %v", err))
		return
	}
	if err := s.engine.SetSecureBoot(r.Context(), r.PathValue("id"), body.Target); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleSetPowerState(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}
	var body struct {
		Target  string `json:"target"`
		Timeout int    `json:"timeout,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.writeError(w, domain.BadRequest("invalid JSON payload: %v", err))
		return
	}
	if body.Target == "" {
		s.writeError(w, domain.BadRequest("target power state is required"))
		return
	}
	if err := s.engine.SetPowerState(r.Context(), r.PathValue("id"), body.Target); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleSetProvisionState(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}
	var req engine.ProvisionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, domain.BadRequest("invalid JSON payload: %v", err))
		return
	}
	if req.Target == "" {
		s.writeError(w, domain.BadRequest("target provision verb is required"))
		return
	}
	if err := s.engine.ChangeProvisionState(r.Context(), r.PathValue("id"), req); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleSetRAIDConfig(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}
	var target map[string]any
	if err := json.NewDecoder(r.Body).Decode(&target); err != nil {
		s.writeError(w, domain.BadRequest("invalid RAID JSON payload: %v", err))
		return
	}
	if err := s.engine.SetTargetRAIDConfig(r.Context(), r.PathValue("id"), target); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSupportedBootDevices(w http.ResponseWriter, r *http.Request) {
	if _, err := s.store.GetNode(r.Context(), r.PathValue("id")); err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"supported_boot_devices": []string{"cdrom", "disk", "pxe", "bios"},
	})
}

func (s *Server) handleListVIFs(w http.ResponseWriter, r *http.Request) {
	if _, err := s.store.GetNode(r.Context(), r.PathValue("id")); err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"vifs": []any{}})
}

func (s *Server) handleGetBootDevice(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}
	cfg, err := s.engine.GetBootDevice(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"boot_device": cfg.Device,
		"persistent":  cfg.Persistent,
	})
}

func (s *Server) handleSetBootDevice(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}
	var body struct {
		BootDevice string `json:"boot_device"`
		Persistent bool   `json:"persistent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.writeError(w, domain.BadRequest("invalid JSON payload: %v", err))
		return
	}
	if body.BootDevice == "" {
		s.writeError(w, domain.BadRequest("boot_device is required"))
		return
	}
	err := s.engine.SetBootDevice(r.Context(), r.PathValue("id"), bmc.BootConfig{
		Device:     body.BootDevice,
		Persistent: body.Persistent,
	})
	if err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListVirtualMedia(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}
	vms, err := s.engine.ListVirtualMedia(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, vms)
}

func (s *Server) handleAttachVirtualMedia(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}
	var vm domain.VirtualMedia
	if err := json.NewDecoder(r.Body).Decode(&vm); err != nil {
		s.writeError(w, domain.BadRequest("invalid JSON payload: %v", err))
		return
	}
	if err := s.engine.AttachVirtualMedia(r.Context(), r.PathValue("id"), vm); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDetachVirtualMedia(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		s.writeError(w, domain.BadRequest("provisioning engine not configured"))
		return
	}
	var types []string
	if dt := r.URL.Query().Get("device_types"); dt != "" {
		for _, part := range strings.Split(dt, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				types = append(types, trimmed)
			}
		}
	}
	if err := s.engine.DetachVirtualMedia(r.Context(), r.PathValue("id"), types); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetInventory(w http.ResponseWriter, r *http.Request) {
	node, err := s.store.GetNode(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	inv, err := s.store.GetInventory(r.Context(), node.UUID)
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, inv)
}

func (s *Server) handleListBIOSSettings(w http.ResponseWriter, r *http.Request) {
	node, err := s.store.GetNode(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	settings, err := s.store.GetBIOSSettings(r.Context(), node.UUID)
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"bios": settings})
}

func (s *Server) handleGetBIOSSetting(w http.ResponseWriter, r *http.Request) {
	node, err := s.store.GetNode(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	settings, err := s.store.GetBIOSSettings(r.Context(), node.UUID)
	if err != nil {
		s.writeError(w, err)
		return
	}
	name := r.PathValue("setting")
	for _, setting := range settings {
		if setting.Name == name {
			s.writeJSON(w, http.StatusOK, map[string]any{name: setting})
			return
		}
	}
	s.writeError(w, domain.NotFound("BIOS setting %q not found for node %s", name, node.UUID))
}

func (s *Server) handleListFirmwareComponents(w http.ResponseWriter, r *http.Request) {
	node, err := s.store.GetNode(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	comps, err := s.store.GetFirmwareComponents(r.Context(), node.UUID)
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"firmware": comps})
}

func (s *Server) handleListPorts(w http.ResponseWriter, r *http.Request) {
	nodeUUID := r.URL.Query().Get("node")
	if nodeUUID == "" {
		nodeUUID = r.URL.Query().Get("node_uuid")
	}
	ports, err := s.store.ListPorts(r.Context(), nodeUUID)
	if err != nil {
		s.writeError(w, err)
		return
	}
	if addr := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("address"))); addr != "" {
		filtered := make([]*domain.Port, 0, 1)
		for _, p := range ports {
			if strings.ToLower(p.Address) == addr {
				filtered = append(filtered, p)
			}
		}
		ports = filtered
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"ports": ports})
}

func (s *Server) handleListNodePorts(w http.ResponseWriter, r *http.Request) {
	node, err := s.store.GetNode(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	ports, err := s.store.ListPorts(r.Context(), node.UUID)
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"ports": ports})
}

func (s *Server) handleCreatePort(w http.ResponseWriter, r *http.Request) {
	var port domain.Port
	if err := json.NewDecoder(r.Body).Decode(&port); err != nil {
		s.writeError(w, domain.BadRequest("invalid JSON payload: %v", err))
		return
	}
	if port.NodeUUID == "" || port.Address == "" {
		s.writeError(w, domain.BadRequest("node_uuid and address are required"))
		return
	}
	if port.UUID == "" {
		port.UUID = newUUIDv4()
	}
	if port.LocalLinkConnection == nil {
		port.LocalLinkConnection = map[string]any{}
	}
	if port.Extra == nil {
		port.Extra = map[string]any{}
	}
	port.CreatedAt = time.Now().UTC()

	if err := s.store.CreatePort(r.Context(), &port); err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusCreated, &port)
}

func (s *Server) handleGetPort(w http.ResponseWriter, r *http.Request) {
	port, err := s.store.GetPort(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, port)
}

func (s *Server) handlePatchPort(w http.ResponseWriter, r *http.Request) {
	port, err := s.store.GetPort(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	var ops []PatchOp
	if err := json.NewDecoder(r.Body).Decode(&ops); err != nil {
		s.writeError(w, domain.BadRequest("invalid JSON patch payload: %v", err))
		return
	}
	if err := applyJSONPatch(port, ops); err != nil {
		s.writeError(w, err)
		return
	}
	now := time.Now().UTC()
	port.UpdatedAt = &now
	if err := s.store.UpdatePort(r.Context(), port); err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, port)
}

func (s *Server) handleDeletePort(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeletePort(r.Context(), r.PathValue("id")); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		s.logger.Error("failed to encode json response", "err", err)
	}
}

// writeError formats errors in OpenStack Ironic's WSME/Pecan error_message envelope
// so Gophercloud parses faultstring and status codes accurately.
func (s *Server) writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	faultCode := "Server"
	msg := err.Error()

	var apiErr *domain.APIError
	if errors.As(err, &apiErr) {
		status = apiErr.StatusCode
		if apiErr.FaultCode != "" {
			faultCode = apiErr.FaultCode
		}
		msg = apiErr.Error()
	}

	inner, _ := json.Marshal(map[string]any{
		"faultcode":   faultCode,
		"faultstring": msg,
		"debuginfo":   nil,
	})
	s.writeJSON(w, status, map[string]string{
		"error_message": string(inner),
	})
}

func ensureNodeMaps(n *domain.Node) {
	if n.DriverInfo == nil {
		n.DriverInfo = map[string]any{}
	}
	if n.DriverInternalInfo == nil {
		n.DriverInternalInfo = map[string]any{}
	}
	if n.InstanceInfo == nil {
		n.InstanceInfo = map[string]any{}
	}
	if n.Properties == nil {
		n.Properties = map[string]any{}
	}
	if n.Extra == nil {
		n.Extra = map[string]any{}
	}
	if n.RAIDConfig == nil {
		n.RAIDConfig = map[string]any{}
	}
	if n.TargetRAIDConfig == nil {
		n.TargetRAIDConfig = map[string]any{}
	}
	if n.CleanStep == nil {
		n.CleanStep = map[string]any{}
	}
	if n.DeployStep == nil {
		n.DeployStep = map[string]any{}
	}
	if n.ServiceStep == nil {
		n.ServiceStep = map[string]any{}
	}
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
