package migrate

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/sarcastic-metal/sarcastic/internal/domain"
	"github.com/sarcastic-metal/sarcastic/internal/store"
)

// IronicImportConfig configures a zero-reboot live state import from OpenStack Ironic.
type IronicImportConfig struct {
	Endpoint     string            // e.g. http://ironic.baremetal-operator-system:6385
	Username     string            // Optional HTTP Basic Auth username
	Password     string            // Optional HTTP Basic Auth password
	Microversion string            // Default "1.89"
	Insecure     bool              // Skip TLS certificate verification
	DryRun       bool              // Inspect and report without writing to destination store
	Transport    http.RoundTripper // Optional custom transport for tests
}

// Report summarizes records imported during migration.
type Report struct {
	NodesImported    int
	NodesUpdated     int
	PortsImported    int
	Inventories      int
	BIOSSets         int
	FirmwareSets     int
	SkippedWarnings  []string
}

// ImportFromIronic pulls all nodes, ports, inspection inventories, BIOS settings,
// and firmware components from a running OpenStack Ironic API and writes them
// into dst while preserving exact UUIDs and provision states (including active hosts).
func ImportFromIronic(ctx context.Context, cfg IronicImportConfig, dst store.Store) (*Report, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if base == "" {
		return nil, fmt.Errorf("ironic endpoint is required")
	}
	base = strings.TrimSuffix(base, "/v1")
	mv := cfg.Microversion
	if mv == "" {
		mv = "1.89"
	}

	tr := cfg.Transport
	if tr == nil {
		tr = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: cfg.Insecure}, //nolint:gosec
		}
	}
	client := &http.Client{Transport: tr, Timeout: 30 * time.Second}

	getJSON := func(path string, out any) (int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-OpenStack-Ironic-API-Version", mv)
		if cfg.Username != "" {
			req.SetBasicAuth(cfg.Username, cfg.Password)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if err != nil {
			return resp.StatusCode, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return resp.StatusCode, fmt.Errorf("GET %s returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		if out != nil && len(body) > 0 {
			if err := json.Unmarshal(body, out); err != nil {
				return resp.StatusCode, err
			}
		}
		return resp.StatusCode, nil
	}

	report := &Report{}

	// 1. Paginate all nodes (/v1/nodes/detail)
	var allNodes []domain.Node
	marker := ""
	for {
		path := "/v1/nodes/detail?limit=100"
		if marker != "" {
			path += "&marker=" + marker
		}
		var page struct {
			Nodes []domain.Node `json:"nodes"`
		}
		if _, err := getJSON(path, &page); err != nil {
			return nil, fmt.Errorf("list ironic nodes: %w", err)
		}
		allNodes = append(allNodes, page.Nodes...)
		if len(page.Nodes) < 100 {
			break
		}
		marker = page.Nodes[len(page.Nodes)-1].UUID
	}

	for i := range allNodes {
		n := &allNodes[i]
		if n.CreatedAt.IsZero() {
			n.CreatedAt = time.Now().UTC()
		}
		if !cfg.DryRun {
			if err := dst.CreateNode(ctx, n); err != nil {
				if errors.Is(err, domain.ErrConflict) {
					if err2 := dst.UpdateNode(ctx, n); err2 != nil {
						return nil, fmt.Errorf("update existing node %s: %w", n.UUID, err2)
					}
					report.NodesUpdated++
				} else {
					return nil, fmt.Errorf("create node %s: %w", n.UUID, err)
				}
			} else {
				report.NodesImported++
			}
		} else {
			report.NodesImported++
		}

		// Best-effort sub-resources: inventory, bios, firmware
		var inv domain.Inventory
		if status, err := getJSON("/v1/nodes/"+n.UUID+"/inventory", &inv); err == nil {
			if !cfg.DryRun {
				_ = dst.SaveInventory(ctx, n.UUID, &inv)
			}
			report.Inventories++
		} else if status != http.StatusNotFound {
			report.SkippedWarnings = append(report.SkippedWarnings, fmt.Sprintf("node %s inventory: %v", n.UUID, err))
		}

		var biosResp struct {
			BIOS []domain.BIOSSetting `json:"bios"`
		}
		if status, err := getJSON("/v1/nodes/"+n.UUID+"/bios", &biosResp); err == nil && len(biosResp.BIOS) > 0 {
			if !cfg.DryRun {
				_ = dst.SaveBIOSSettings(ctx, n.UUID, biosResp.BIOS)
			}
			report.BIOSSets++
		} else if err != nil && status != http.StatusNotFound {
			report.SkippedWarnings = append(report.SkippedWarnings, fmt.Sprintf("node %s bios: %v", n.UUID, err))
		}

		var fwResp struct {
			Firmware []domain.FirmwareComponent `json:"firmware"`
		}
		if status, err := getJSON("/v1/nodes/"+n.UUID+"/firmware", &fwResp); err == nil && len(fwResp.Firmware) > 0 {
			if !cfg.DryRun {
				_ = dst.SaveFirmwareComponents(ctx, n.UUID, fwResp.Firmware)
			}
			report.FirmwareSets++
		} else if err != nil && status != http.StatusNotFound {
			report.SkippedWarnings = append(report.SkippedWarnings, fmt.Sprintf("node %s firmware: %v", n.UUID, err))
		}
	}

	// 2. Paginate all ports (/v1/ports/detail)
	marker = ""
	for {
		path := "/v1/ports/detail?limit=100"
		if marker != "" {
			path += "&marker=" + marker
		}
		var page struct {
			Ports []domain.Port `json:"ports"`
		}
		if _, err := getJSON(path, &page); err != nil {
			return nil, fmt.Errorf("list ironic ports: %w", err)
		}
		for i := range page.Ports {
			p := &page.Ports[i]
			if p.CreatedAt.IsZero() {
				p.CreatedAt = time.Now().UTC()
			}
			if !cfg.DryRun {
				if err := dst.CreatePort(ctx, p); err != nil && !errors.Is(err, domain.ErrConflict) {
					return nil, fmt.Errorf("create port %s: %w", p.UUID, err)
				}
			}
			report.PortsImported++
		}
		if len(page.Ports) < 100 {
			break
		}
		marker = page.Ports[len(page.Ports)-1].UUID
	}

	return report, nil
}

// CopyStore migrates all nodes, ports, inventories, BIOS settings, and firmware
// components from one sarcastic Store backend to another (e.g. SQLite -> PostgreSQL HA).
func CopyStore(ctx context.Context, src, dst store.Store) (*Report, error) {
	report := &Report{}

	nodes, err := src.ListNodes(ctx, store.NodeFilter{})
	if err != nil {
		return nil, fmt.Errorf("list source nodes: %w", err)
	}
	for _, n := range nodes {
		if err := dst.CreateNode(ctx, n); err != nil {
			if errors.Is(err, domain.ErrConflict) {
				if err2 := dst.UpdateNode(ctx, n); err2 != nil {
					return nil, err2
				}
				report.NodesUpdated++
			} else {
				return nil, err
			}
		} else {
			report.NodesImported++
		}

		if inv, err := src.GetInventory(ctx, n.UUID); err == nil {
			if err := dst.SaveInventory(ctx, n.UUID, inv); err != nil {
				return nil, err
			}
			report.Inventories++
		}
		if bios, err := src.GetBIOSSettings(ctx, n.UUID); err == nil && len(bios) > 0 {
			if err := dst.SaveBIOSSettings(ctx, n.UUID, bios); err != nil {
				return nil, err
			}
			report.BIOSSets++
		}
		if fw, err := src.GetFirmwareComponents(ctx, n.UUID); err == nil && len(fw) > 0 {
			if err := dst.SaveFirmwareComponents(ctx, n.UUID, fw); err != nil {
				return nil, err
			}
			report.FirmwareSets++
		}
	}

	ports, err := src.ListPorts(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("list source ports: %w", err)
	}
	for _, p := range ports {
		if err := dst.CreatePort(ctx, p); err != nil && !errors.Is(err, domain.ErrConflict) {
			return nil, err
		}
		report.PortsImported++
	}
	return report, nil
}
