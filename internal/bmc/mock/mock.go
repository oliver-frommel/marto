package mock

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/domain"
)

type hostState struct {
	power    domain.PowerState
	health   domain.HealthState
	boot     bmc.BootConfig
	vmedia   map[string]domain.VirtualMedia
	bios     []domain.BIOSSetting
	firmware []domain.FirmwareComponent
	raid     map[string]any
}

// Driver is a deterministic in-memory Redfish BMC driver for unit/contract tests
// and local development without physical hardware.
type Driver struct {
	mu    sync.Mutex
	hosts map[string]*hostState
	jobs  map[string]*bmc.JobStatus
}

func New() *Driver {
	return &Driver{
		hosts: make(map[string]*hostState),
		jobs:  make(map[string]*bmc.JobStatus),
	}
}

func (d *Driver) hostLocked(ep bmc.Endpoint) *hostState {
	key := ep.Address
	if key == "" {
		key = "default"
	}
	h, ok := d.hosts[key]
	if !ok {
		now := time.Now().UTC()
		h = &hostState{
			power:  domain.PowerOff,
			health: domain.HealthOK,
			boot:   bmc.BootConfig{Device: "disk", Mode: "uefi"},
			vmedia: make(map[string]domain.VirtualMedia),
			bios: []domain.BIOSSetting{
				{Name: "BootMode", Value: "Uefi", AttributeType: "Enumeration", AllowableValues: []string{"Bios", "Uefi"}},
				{Name: "ProcVirtualization", Value: "Enabled", AttributeType: "Enumeration", AllowableValues: []string{"Enabled", "Disabled"}},
			},
			firmware: []domain.FirmwareComponent{
				{Component: "bios", InitialVersion: "2.18.0", CurrentVersion: "2.18.0", CreatedAt: now},
				{Component: "bmc", InitialVersion: "7.10.50.00", CurrentVersion: "7.10.50.00", CreatedAt: now},
			},
		}
		d.hosts[key] = h
	}
	return h
}

func (d *Driver) Validate(_ context.Context, ep bmc.Endpoint) error {
	if ep.Address == "" {
		return domain.BadRequest("missing driver_info.redfish_address")
	}
	return nil
}

func (d *Driver) GetPowerState(_ context.Context, ep bmc.Endpoint) (domain.PowerState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hostLocked(ep).power, nil
}

func (d *Driver) SetPowerState(_ context.Context, ep bmc.Endpoint, target string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hostLocked(ep)
	switch target {
	case "power on", "rebooting", "soft rebooting":
		h.power = domain.PowerOn
	case "power off", "soft power off":
		h.power = domain.PowerOff
	default:
		return domain.BadRequest("unsupported power state target %q", target)
	}
	return nil
}

func (d *Driver) GetHealth(_ context.Context, ep bmc.Endpoint) (domain.HealthState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hostLocked(ep).health, nil
}

func (d *Driver) GetBootDevice(_ context.Context, ep bmc.Endpoint) (bmc.BootConfig, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hostLocked(ep).boot, nil
}

func (d *Driver) SetBootDevice(_ context.Context, ep bmc.Endpoint, cfg bmc.BootConfig) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hostLocked(ep)
	if cfg.Device != "" {
		h.boot.Device = cfg.Device
	}
	h.boot.Persistent = cfg.Persistent
	if cfg.Mode != "" {
		h.boot.Mode = cfg.Mode
	}
	if cfg.SecureBoot != nil {
		h.boot.SecureBoot = cfg.SecureBoot
	}
	return nil
}

func (d *Driver) ListVirtualMedia(_ context.Context, ep bmc.Endpoint) ([]domain.VirtualMedia, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hostLocked(ep)
	out := make([]domain.VirtualMedia, 0, len(h.vmedia))
	for _, vm := range h.vmedia {
		out = append(out, vm)
	}
	return out, nil
}

func (d *Driver) AttachVirtualMedia(_ context.Context, ep bmc.Endpoint, deviceType, imageURL string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hostLocked(ep)
	if deviceType == "" {
		deviceType = "cdrom"
	}
	h.vmedia[deviceType] = domain.VirtualMedia{
		DeviceType: deviceType,
		ImageURL:   imageURL,
	}
	return nil
}

func (d *Driver) DetachVirtualMedia(_ context.Context, ep bmc.Endpoint, deviceType string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hostLocked(ep)
	if deviceType == "" {
		clear(h.vmedia)
		return nil
	}
	delete(h.vmedia, deviceType)
	return nil
}

func (d *Driver) InspectHardware(_ context.Context, ep bmc.Endpoint) (*domain.Inventory, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hostLocked(ep)
	bootMode := h.boot.Mode
	if bootMode == "" {
		bootMode = "uefi"
	}
	mac := "52:54:00:aa:bb:01"
	iface := map[string]any{
		"name":        "NIC.Integrated.1-1-1",
		"mac_address": mac,
		"speed_mbps":  10000,
		"has_carrier": true,
		"vendor":      "Broadcom",
		"product":     "NetXtreme BCM57416",
	}
	return &domain.Inventory{
		Inventory: map[string]any{
			"bmc_address": ep.Address,
			"hostname":    "mock-host",
			"boot": map[string]any{
				"current_boot_mode": bootMode,
			},
			"cpu": map[string]any{
				"architecture": "x86_64",
				"count":        32,
				"frequency":    "2400",
				"model_name":   "Intel(R) Xeon(R) Gold 6338 CPU @ 2.00GHz",
				"flags":        []string{},
			},
			"memory": map[string]any{
				"physical_mb": 65536,
				"total":       int64(65536) * 1024 * 1024,
			},
			"interfaces": []any{iface},
			"disks": []any{
				map[string]any{
					"name":       "Disk.Bay.0",
					"size":       int64(960197124096),
					"rotational": false,
					"model":      "DELLBOSS VD",
					"vendor":     "Dell",
					"serial":     "MOCKDISK0001",
					"wwn":        "0x5000c500a1b2c3d4",
				},
			},
			"system_vendor": map[string]any{
				"manufacturer":  "Dell Inc.",
				"product_name":  "PowerEdge R650",
				"serial_number": "MOCKTAG01",
				"firmware": map[string]any{
					"vendor":     "Dell Inc.",
					"version":    "2.18.0",
					"build_date": "",
				},
			},
		},
		PluginData: map[string]any{
			"all_interfaces": map[string]any{
				"NIC.Integrated.1-1-1": map[string]any{
					"name":        "NIC.Integrated.1-1-1",
					"mac_address": mac,
					"speed_mbps":  10000,
					"has_carrier": true,
					"pxe_enabled": false,
				},
			},
			"valid_interfaces": map[string]any{
				"NIC.Integrated.1-1-1": map[string]any{
					"name":        "NIC.Integrated.1-1-1",
					"mac_address": mac,
					"speed_mbps":  10000,
					"has_carrier": true,
					"pxe_enabled": false,
				},
			},
			"macs": []string{mac},
			"configuration": map[string]any{
				"collectors": []string{"redfish-oob"},
				"managers": []map[string]any{
					{"name": "marto-mock", "version": "1.0"},
				},
			},
		},
	}, nil
}

func (d *Driver) GetBIOSSettings(_ context.Context, ep bmc.Endpoint) ([]domain.BIOSSetting, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hostLocked(ep)
	cp := make([]domain.BIOSSetting, len(h.bios))
	copy(cp, h.bios)
	return cp, nil
}

func (d *Driver) ApplyBIOSSettings(_ context.Context, ep bmc.Endpoint, settings map[string]any) (*bmc.JobStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hostLocked(ep)
	for k, v := range settings {
		updated := false
		for i := range h.bios {
			if h.bios[i].Name == k {
				h.bios[i].Value = v
				updated = true
				break
			}
		}
		if !updated {
			h.bios = append(h.bios, domain.BIOSSetting{Name: k, Value: v})
		}
	}
	job := &bmc.JobStatus{ID: fmt.Sprintf("JID_BIOS_%d", time.Now().UnixNano()), State: "Completed", Percent: 100}
	d.jobs[job.ID] = job
	return job, nil
}

func (d *Driver) ResetBIOS(_ context.Context, _ bmc.Endpoint) (*bmc.JobStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	job := &bmc.JobStatus{ID: fmt.Sprintf("JID_RESET_%d", time.Now().UnixNano()), State: "Completed", Percent: 100}
	d.jobs[job.ID] = job
	return job, nil
}

func (d *Driver) GetFirmwareComponents(_ context.Context, ep bmc.Endpoint) ([]domain.FirmwareComponent, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.hostLocked(ep)
	cp := make([]domain.FirmwareComponent, len(h.firmware))
	copy(cp, h.firmware)
	return cp, nil
}

func (d *Driver) UpdateFirmware(_ context.Context, _ bmc.Endpoint, _ string, _ []string) (*bmc.JobStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	job := &bmc.JobStatus{ID: fmt.Sprintf("JID_FW_%d", time.Now().UnixNano()), State: "Completed", Percent: 100}
	d.jobs[job.ID] = job
	return job, nil
}

func (d *Driver) ApplyRAIDConfig(_ context.Context, ep bmc.Endpoint, target map[string]any) (*bmc.JobStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.hostLocked(ep).raid = target
	job := &bmc.JobStatus{ID: fmt.Sprintf("JID_RAID_%d", time.Now().UnixNano()), State: "Completed", Percent: 100}
	d.jobs[job.ID] = job
	return job, nil
}

func (d *Driver) DeleteRAIDConfig(_ context.Context, ep bmc.Endpoint) (*bmc.JobStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.hostLocked(ep).raid = nil
	job := &bmc.JobStatus{ID: fmt.Sprintf("JID_RAID_DEL_%d", time.Now().UnixNano()), State: "Completed", Percent: 100}
	d.jobs[job.ID] = job
	return job, nil
}

func (d *Driver) PollJob(_ context.Context, _ bmc.Endpoint, jobID string) (*bmc.JobStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	job, ok := d.jobs[jobID]
	if !ok {
		return nil, domain.NotFound("job %s not found", jobID)
	}
	return job, nil
}
