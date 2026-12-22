package domain

import "time"

// ProvisionState mirrors OpenStack Ironic's baremetal node provision states.
type ProvisionState string

const (
	StateEnroll        ProvisionState = "enroll"
	StateVerifying     ProvisionState = "verifying"
	StateManageable    ProvisionState = "manageable"
	StateInspecting    ProvisionState = "inspecting"
	StateInspectWait   ProvisionState = "inspect wait"
	StateInspectFailed ProvisionState = "inspect failed"
	StateCleaning      ProvisionState = "cleaning"
	StateCleanWait     ProvisionState = "clean wait"
	StateCleanFailed   ProvisionState = "clean failed"
	StateAvailable     ProvisionState = "available"
	StateDeploying     ProvisionState = "deploying"
	StateWaitCallback  ProvisionState = "wait call-back"
	StateDeployFailed  ProvisionState = "deploy failed"
	StateActive        ProvisionState = "active"
	StateDeleting      ProvisionState = "deleting"
	StateError         ProvisionState = "error"
	StateAdopting      ProvisionState = "adopting"
	StateAdoptFailed   ProvisionState = "adopt failed"
	StateServicing     ProvisionState = "servicing"
	StateServiceWait   ProvisionState = "service wait"
	StateServiceFailed ProvisionState = "service failed"
)

// ProvisionVerb is a requested transition verb sent to PUT /v1/nodes/{id}/states/provision.
type ProvisionVerb string

const (
	VerbManage  ProvisionVerb = "manage"
	VerbProvide ProvisionVerb = "provide"
	VerbInspect ProvisionVerb = "inspect"
	VerbClean   ProvisionVerb = "clean"
	VerbActive  ProvisionVerb = "active"
	VerbDeleted ProvisionVerb = "deleted"
	VerbAbort   ProvisionVerb = "abort"
	VerbAdopt   ProvisionVerb = "adopt"
	VerbService ProvisionVerb = "service"
)

// PowerState represents out-of-band BMC power status.
type PowerState string

const (
	PowerOn      PowerState = "power on"
	PowerOff     PowerState = "power off"
	PowerUnknown PowerState = ""
)

// HealthState maps to Ironic microversion 1.109 BMC health status.
type HealthState string

const (
	HealthOK       HealthState = "OK"
	HealthWarning  HealthState = "Warning"
	HealthCritical HealthState = "Critical"
	HealthNone     HealthState = ""
)

// Node is the canonical bare-metal host model matching the Ironic v1 JSON contract.
type Node struct {
	UUID                   string         `json:"uuid"`
	Name                   string         `json:"name,omitempty"`
	Driver                 string         `json:"driver"`
	DriverInfo             map[string]any `json:"driver_info"`
	DriverInternalInfo     map[string]any `json:"driver_internal_info"`
	InstanceUUID           *string        `json:"instance_uuid"`
	InstanceInfo           map[string]any `json:"instance_info"`
	Properties             map[string]any `json:"properties"`
	Extra                  map[string]any `json:"extra"`
	ProvisionState         ProvisionState `json:"provision_state"`
	TargetProvisionState   ProvisionState `json:"target_provision_state,omitempty"`
	PowerState             PowerState     `json:"power_state,omitempty"`
	TargetPowerState       PowerState     `json:"target_power_state,omitempty"`
	Maintenance            bool           `json:"maintenance"`
	MaintenanceReason      *string        `json:"maintenance_reason"`
	LastError              *string        `json:"last_error"`
	AutomatedClean         *bool          `json:"automated_clean"`
	BootInterface          string         `json:"boot_interface,omitempty"`
	ConsoleInterface       string         `json:"console_interface,omitempty"`
	DeployInterface        string         `json:"deploy_interface,omitempty"`
	InspectInterface       string         `json:"inspect_interface,omitempty"`
	ManagementInterface    string         `json:"management_interface,omitempty"`
	PowerInterface         string         `json:"power_interface,omitempty"`
	RAIDInterface          string         `json:"raid_interface,omitempty"`
	RescueInterface        string         `json:"rescue_interface,omitempty"`
	BIOSInterface          string         `json:"bios_interface,omitempty"`
	FirmwareInterface      string         `json:"firmware_interface,omitempty"`
	VendorInterface        string         `json:"vendor_interface,omitempty"`
	NetworkInterface       string         `json:"network_interface,omitempty"`
	StorageInterface       string         `json:"storage_interface,omitempty"`
	ConductorGroup         string         `json:"conductor_group,omitempty"`
	Owner                  string         `json:"owner,omitempty"`
	NetworkData            map[string]any `json:"network_data,omitempty"`
	ResourceClass          string         `json:"resource_class,omitempty"`
	BootMode               string         `json:"boot_mode,omitempty"`
	SecureBoot             *bool          `json:"secure_boot"`
	DisablePowerOff        bool           `json:"disable_power_off"`
	Health                 HealthState    `json:"health,omitempty"`
	RAIDConfig             map[string]any `json:"raid_config"`
	TargetRAIDConfig       map[string]any `json:"target_raid_config"`
	CleanStep              map[string]any `json:"clean_step"`
	DeployStep             map[string]any `json:"deploy_step"`
	ServiceStep            map[string]any `json:"service_step"`
	Protected              bool           `json:"protected"`
	ProtectedReason        *string        `json:"protected_reason"`
	CreatedAt              time.Time      `json:"created_at"`
	UpdatedAt              *time.Time     `json:"updated_at"`
	ProvisionUpdatedAt     *time.Time     `json:"provision_updated_at"`
	InspectionStartedAt    *time.Time     `json:"inspection_started_at"`
	InspectionFinishedAt   *time.Time     `json:"inspection_finished_at"`
}

// Port represents a bare-metal NIC registered in Ironic.
type Port struct {
	UUID                string         `json:"uuid"`
	NodeUUID            string         `json:"node_uuid"`
	Address             string         `json:"address"`
	PXEEnabled          bool           `json:"pxe_enabled"`
	LocalLinkConnection map[string]any `json:"local_link_connection"`
	Extra               map[string]any `json:"extra"`
	CreatedAt           time.Time      `json:"created_at"`
	UpdatedAt           *time.Time     `json:"updated_at"`
}

// VirtualMedia represents an attached virtual media device (microversion 1.89/1.93).
type VirtualMedia struct {
	DeviceType          string `json:"device_type"`
	ImageURL            string `json:"image_url"`
	ImageDownloadSource string `json:"image_download_source,omitempty"`
}

// BIOSSetting mirrors Ironic /v1/nodes/{id}/bios entries for HostFirmwareSettings.
type BIOSSetting struct {
	Name            string   `json:"name"`
	Value           any      `json:"value"`
	AttributeType   string   `json:"attribute_type,omitempty"`
	AllowableValues []string `json:"allowable_values,omitempty"`
	LowerBound      *int64   `json:"lower_bound,omitempty"`
	UpperBound      *int64   `json:"upper_bound,omitempty"`
	MinLength       *int     `json:"min_length,omitempty"`
	MaxLength       *int     `json:"max_length,omitempty"`
	ReadOnly        *bool    `json:"read_only,omitempty"`
	ResetRequired   *bool    `json:"reset_required,omitempty"`
	Unique          *bool    `json:"unique,omitempty"`
}

// FirmwareComponent mirrors Ironic /v1/nodes/{id}/firmware entries for HostFirmwareComponents.
type FirmwareComponent struct {
	Component               string     `json:"component"`
	InitialVersion          string     `json:"initial_version"`
	CurrentVersion          string     `json:"current_version,omitempty"`
	LastVersionFlashed      string     `json:"last_version_flashed,omitempty"`
	CreatedAt               time.Time  `json:"created_at"`
	UpdatedAt               *time.Time `json:"updated_at"`
}

// Inventory stores built-in in-band inspection payloads (GET /v1/nodes/{id}/inventory).
type Inventory struct {
	Inventory  map[string]any `json:"inventory"`
	PluginData map[string]any `json:"plugin_data"`
}

// Step represents an Ironic clean_step, deploy_step, or service_step.
type Step struct {
	Interface string         `json:"interface"`
	Step      string         `json:"step"`
	Args      map[string]any `json:"args,omitempty"`
	Priority  int            `json:"priority,omitempty"`
}

// ValidationResult is returned by GET /v1/nodes/{id}/validate.
type ValidationResult struct {
	Result bool   `json:"result"`
	Reason string `json:"reason,omitempty"`
}
