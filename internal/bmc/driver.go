package bmc

import (
	"context"

	"github.com/oliver-frommel/marto/internal/domain"
)

// Endpoint holds connection parameters parsed from node.driver_info.
type Endpoint struct {
	Address    string // e.g. https://10.0.0.10 or redfish+https://10.0.0.10/redfish/v1/Systems/System.Embedded.1
	SystemID   string // Optional explicit Redfish System ID (e.g. System.Embedded.1)
	Username   string
	Password   string
	VerifyCA   bool
	CACertPath string
	VendorHint string // e.g. "idrac", "redfish"
}

// BootConfig describes boot device and mode overrides.
type BootConfig struct {
	Device     string // "cdrom", "disk", "pxe", "bios"
	Persistent bool
	Mode       string // "uefi", "bios"
	SecureBoot *bool
}

// JobStatus tracks an asynchronous BMC task (e.g., Dell iDRAC LC Job or Redfish Task).
type JobStatus struct {
	ID         string
	State      string // "Scheduled", "Running", "Completed", "Failed"
	Message    string
	Percent    int
	RebootNeed bool
}

// Driver abstracts out-of-band Redfish management across BMC vendors.
// Dell iDRAC9/10 is the Tier-1 implementation; vendor-specific deviations live
// behind VendorQuirks implementations.
type Driver interface {
	Validate(ctx context.Context, ep Endpoint) error

	// Power & Health
	GetPowerState(ctx context.Context, ep Endpoint) (domain.PowerState, error)
	SetPowerState(ctx context.Context, ep Endpoint, target string) error
	GetHealth(ctx context.Context, ep Endpoint) (domain.HealthState, error)

	// Boot & Virtual Media
	GetBootDevice(ctx context.Context, ep Endpoint) (BootConfig, error)
	SetBootDevice(ctx context.Context, ep Endpoint, cfg BootConfig) error
	ListVirtualMedia(ctx context.Context, ep Endpoint) ([]domain.VirtualMedia, error)
	AttachVirtualMedia(ctx context.Context, ep Endpoint, deviceType, imageURL string) error
	DetachVirtualMedia(ctx context.Context, ep Endpoint, deviceType string) error

	// Out-of-Band Hardware Inspection (Redfish / Metal3 inspectionMode: fast)
	InspectHardware(ctx context.Context, ep Endpoint) (*domain.Inventory, error)

	// BIOS (HostFirmwareSettings)
	GetBIOSSettings(ctx context.Context, ep Endpoint) ([]domain.BIOSSetting, error)
	ApplyBIOSSettings(ctx context.Context, ep Endpoint, settings map[string]any) (*JobStatus, error)
	ResetBIOS(ctx context.Context, ep Endpoint) (*JobStatus, error)

	// Firmware (HostFirmwareComponents)
	GetFirmwareComponents(ctx context.Context, ep Endpoint) ([]domain.FirmwareComponent, error)
	UpdateFirmware(ctx context.Context, ep Endpoint, imageURL string, targets []string) (*JobStatus, error)

	// Hardware RAID
	ApplyRAIDConfig(ctx context.Context, ep Endpoint, target map[string]any) (*JobStatus, error)
	DeleteRAIDConfig(ctx context.Context, ep Endpoint) (*JobStatus, error)

	// Async Job / Task Polling (e.g. Dell LC Jobs & Redfish TaskService)
	PollJob(ctx context.Context, ep Endpoint, jobID string) (*JobStatus, error)
}
