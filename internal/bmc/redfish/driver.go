package redfish

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/bmc/redfish/idrac"
	"github.com/oliver-frommel/marto/internal/domain"
)

// Driver implements bmc.Driver over DMTF Redfish with Tier-1 Dell iDRAC9/iDRAC10 quirks,
// pooled HTTP/TLS connections, X-Auth-Token session reuse, and Write->Verify read-back loops.
type Driver struct {
	transport      http.RoundTripper
	pool           *transportPool
	sessions       *sessionCache
	timeout        time.Duration
	verifyRetries  int
	verifyInterval time.Duration
	httpRetries    int
	httpBackoff    time.Duration
	bmcResetWait   time.Duration
}

// Option configures a Redfish Driver.
type Option func(*Driver)

func WithTransport(tr http.RoundTripper) Option {
	return func(d *Driver) { d.transport = tr }
}

func WithTimeout(t time.Duration) Option {
	return func(d *Driver) { d.timeout = t }
}

// WithVerifyPolicy configures how many times Redfish writes verify via read-back and retry.
func WithVerifyPolicy(retries int, interval time.Duration) Option {
	return func(d *Driver) {
		if retries > 0 {
			d.verifyRetries = retries
		}
		if interval > 0 {
			d.verifyInterval = interval
		}
	}
}

// WithHTTPBackoff configures transient Redfish HTTP retry count and base backoff
// (for 429/502/503/504 and transient network/EOF errors).
func WithHTTPBackoff(retries int, base time.Duration) Option {
	return func(d *Driver) {
		if retries >= 0 {
			d.httpRetries = retries
		}
		if base > 0 {
			d.httpBackoff = base
		}
	}
}

// WithBMCResetWait sets how long to pause after triggering a Manager.Reset recovery.
func WithBMCResetWait(wait time.Duration) Option {
	return func(d *Driver) { d.bmcResetWait = wait }
}

func New(opts ...Option) *Driver {
	d := &Driver{
		pool:           newTransportPool(),
		sessions:       newSessionCache(),
		timeout:        30 * time.Second,
		verifyRetries:  3,
		verifyInterval: 2 * time.Second,
		httpRetries:    3,
		httpBackoff:    200 * time.Millisecond,
		bmcResetWait:   90 * time.Second,
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

type redfishSystem struct {
	ODataID      string `json:"@odata.id"`
	ID           string `json:"Id"`
	Manufacturer string `json:"Manufacturer"`
	Model        string `json:"Model"`
	PowerState   string `json:"PowerState"`
	Status       struct {
		Health       string `json:"Health"`
		HealthRollup string `json:"HealthRollup"`
	} `json:"Status"`
	Boot struct {
		BootSourceOverrideEnabled string `json:"BootSourceOverrideEnabled"`
		BootSourceOverrideTarget  string `json:"BootSourceOverrideTarget"`
		BootSourceOverrideMode    string `json:"BootSourceOverrideMode"`
	} `json:"Boot"`
	Bios       odataID `json:"Bios"`
	SecureBoot odataID `json:"SecureBoot"`
	Storage    odataID `json:"Storage"`
	Links      struct {
		ManagedBy []odataID `json:"ManagedBy"`
	} `json:"Links"`
	Actions struct {
		Reset struct {
			Target string `json:"target"`
		} `json:"#ComputerSystem.Reset"`
	} `json:"Actions"`
}

func (d *Driver) getSystem(ctx context.Context, ep bmc.Endpoint) (*Client, *redfishSystem, string, error) {
	c, err := d.newClient(ep)
	if err != nil {
		return nil, nil, "", err
	}
	sysPath, err := c.resolveSystemPath(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	var sys redfishSystem
	hdr, err := c.get(ctx, sysPath, &sys)
	if err != nil {
		return nil, nil, "", err
	}
	if sys.ODataID == "" {
		sys.ODataID = sysPath
	}
	return c, &sys, hdr.Get("ETag"), nil
}

func (d *Driver) Validate(ctx context.Context, ep bmc.Endpoint) error {
	_, _, _, err := d.getSystem(ctx, ep)
	return err
}

// Close gracefully logs out all cached Redfish sessions (DELETE /SessionService/Sessions/{id})
// and closes idle pooled connections so Dell iDRAC session tables are never leaked across restarts.
func (d *Driver) Close(ctx context.Context) error {
	if d.sessions != nil {
		tr := d.transport
		if tr == nil {
			tr, _ = d.pool.get(bmc.Endpoint{VerifyCA: false}, 5*time.Second)
		}
		httpCli := &http.Client{Transport: tr, Timeout: 5 * time.Second}
		for _, s := range d.sessions.drainAll() {
			target := s.sessionURI
			if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
				target = s.baseURL + target
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
			if err != nil {
				continue
			}
			req.Header.Set("X-Auth-Token", s.token)
			resp, err := httpCli.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
		}
	}
	if d.pool != nil {
		d.pool.mu.Lock()
		for _, tr := range d.pool.transports {
			tr.CloseIdleConnections()
		}
		d.pool.mu.Unlock()
	}
	return nil
}

// ResetBMC triggers a graceful BMC restart (/Managers/{id}/Actions/Manager.Reset)
// used by SKU recovery branches when a Dell iDRAC virtual media or LC job queue wedges.
func (d *Driver) ResetBMC(ctx context.Context, ep bmc.Endpoint) error {
	c, sys, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return err
	}
	mgrPath, err := c.resolveManagerPath(ctx, sys)
	if err != nil {
		return err
	}
	_, _, err = c.post(ctx, mgrPath+"/Actions/Manager.Reset", map[string]string{
		"ResetType": "GracefulRestart",
	}, nil)
	if err != nil {
		return err
	}
	// Invalidate cached session since the BMC is restarting.
	if c.sessions != nil {
		c.sessions.invalidate(c.baseURL, ep.Username)
	}
	return sleepContext(ctx, d.bmcResetWait)
}

func (d *Driver) GetPowerState(ctx context.Context, ep bmc.Endpoint) (domain.PowerState, error) {
	_, sys, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return domain.PowerUnknown, err
	}
	return parseRedfishPowerState(sys.PowerState), nil
}

func parseRedfishPowerState(raw string) domain.PowerState {
	switch strings.ToLower(raw) {
	case "on", "poweringon":
		return domain.PowerOn
	case "off", "poweringoff":
		return domain.PowerOff
	default:
		return domain.PowerUnknown
	}
}

// SetPowerState executes ComputerSystem.Reset and verifies via read-back that the
// BMC actually achieved the requested power state. If GracefulShutdown is ignored
// by the host/BMC, it automatically escalates to ForceOff.
func (d *Driver) SetPowerState(ctx context.Context, ep bmc.Endpoint, target string) error {
	c, sys, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return err
	}
	resetTarget := sys.Actions.Reset.Target
	if resetTarget == "" {
		resetTarget = sys.ODataID + "/Actions/ComputerSystem.Reset"
	}

	var (
		resetType string
		wantPower domain.PowerState
	)
	switch target {
	case "power on":
		if strings.EqualFold(sys.PowerState, "On") {
			return nil
		}
		resetType = "On"
		wantPower = domain.PowerOn
	case "power off":
		if strings.EqualFold(sys.PowerState, "Off") {
			return nil
		}
		resetType = "ForceOff"
		wantPower = domain.PowerOff
	case "soft power off":
		if strings.EqualFold(sys.PowerState, "Off") {
			return nil
		}
		resetType = "GracefulShutdown"
		wantPower = domain.PowerOff
	case "rebooting":
		if strings.EqualFold(sys.PowerState, "Off") {
			resetType = "On"
		} else {
			resetType = "ForceRestart"
		}
		wantPower = domain.PowerOn
	case "soft rebooting":
		if strings.EqualFold(sys.PowerState, "Off") {
			resetType = "On"
		} else {
			resetType = "GracefulRestart"
		}
		wantPower = domain.PowerOn
	default:
		return domain.BadRequest("unsupported power state target %q", target)
	}

	if _, _, err := c.post(ctx, resetTarget, map[string]string{"ResetType": resetType}, nil); err != nil {
		return err
	}

	// Read-back verify that the BMC actually reached wantPower.
	if d.waitPowerState(ctx, c, sys.ODataID, wantPower) {
		return nil
	}

	// Escalate ignored soft power off to ForceOff.
	if target == "soft power off" {
		if _, _, err := c.post(ctx, resetTarget, map[string]string{"ResetType": "ForceOff"}, nil); err != nil {
			return err
		}
		if d.waitPowerState(ctx, c, sys.ODataID, domain.PowerOff) {
			return nil
		}
	}

	return fmt.Errorf("bmc did not reach expected power state %q after %s", wantPower, resetType)
}

func (d *Driver) waitPowerState(ctx context.Context, c *Client, sysPath string, want domain.PowerState) bool {
	for attempt := 0; attempt < d.verifyRetries; attempt++ {
		var cur redfishSystem
		if _, err := c.get(ctx, sysPath, &cur); err == nil && parseRedfishPowerState(cur.PowerState) == want {
			return true
		}
		if attempt+1 < d.verifyRetries {
			if err := sleepContext(ctx, d.verifyInterval); err != nil {
				return false
			}
		}
	}
	return false
}

func (d *Driver) GetHealth(ctx context.Context, ep bmc.Endpoint) (domain.HealthState, error) {
	_, sys, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return domain.HealthNone, err
	}
	raw := sys.Status.HealthRollup
	if raw == "" {
		raw = sys.Status.Health
	}
	switch strings.ToUpper(raw) {
	case "OK":
		return domain.HealthOK, nil
	case "WARNING":
		return domain.HealthWarning, nil
	case "CRITICAL":
		return domain.HealthCritical, nil
	default:
		return domain.HealthNone, nil
	}
}

func (d *Driver) GetBootDevice(ctx context.Context, ep bmc.Endpoint) (bmc.BootConfig, error) {
	_, sys, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return bmc.BootConfig{}, err
	}
	return bmc.BootConfig{
		Device:     redfishTargetToIronic(sys.Boot.BootSourceOverrideTarget),
		Persistent: strings.EqualFold(sys.Boot.BootSourceOverrideEnabled, "Continuous"),
		Mode:       redfishModeToIronic(sys.Boot.BootSourceOverrideMode),
	}, nil
}

// SetBootDevice patches System.Boot and verifies via read-back that the BMC actually
// persisted the boot override (retrying with fresh ETag if silently dropped).
func (d *Driver) SetBootDevice(ctx context.Context, ep bmc.Endpoint, cfg bmc.BootConfig) error {
	wantTarget := ironicTargetToRedfish(cfg.Device)
	wantMode := ""
	if cfg.Mode != "" {
		wantMode = ironicModeToRedfish(cfg.Mode)
	}

	var lastErr error
	for attempt := 0; attempt < d.verifyRetries; attempt++ {
		c, sys, etag, err := d.getSystem(ctx, ep)
		if err != nil {
			return err
		}
		boot := map[string]any{}
		if cfg.Device != "" {
			boot["BootSourceOverrideTarget"] = wantTarget
			if cfg.Persistent {
				boot["BootSourceOverrideEnabled"] = "Continuous"
			} else {
				boot["BootSourceOverrideEnabled"] = "Once"
			}
		}
		if wantMode != "" {
			boot["BootSourceOverrideMode"] = wantMode
		}
		if len(boot) > 0 {
			if _, _, err := c.patch(ctx, sys.ODataID, map[string]any{"Boot": boot}, etag, nil); err != nil {
				lastErr = err
				continue
			}
			// Read-back verify
			var check redfishSystem
			if _, err := c.get(ctx, sys.ODataID, &check); err != nil {
				lastErr = err
				continue
			}
			// Read-back verify: require BootSourceOverrideTarget to stick (some minimal
			// BMCs like qemu-bmc treat BootSourceOverrideMode as a static string).
			targetOK := cfg.Device == "" || strings.EqualFold(check.Boot.BootSourceOverrideTarget, wantTarget)
			if !targetOK {
				lastErr = fmt.Errorf("bmc ignored boot override: got target=%q, want target=%q",
					check.Boot.BootSourceOverrideTarget, wantTarget)
				if err := sleepContext(ctx, d.verifyInterval); err != nil {
					return err
				}
				continue
			}
		}
		if cfg.SecureBoot != nil && sys.SecureBoot.ODataID != "" {
			if _, _, err := c.patch(ctx, sys.SecureBoot.ODataID, map[string]any{
				"SecureBootEnable": *cfg.SecureBoot,
			}, "", nil); err != nil {
				return err
			}
		}
		return nil
	}
	return lastErr
}

type redfishVirtualMedia struct {
	ODataID        string   `json:"@odata.id"`
	ID             string   `json:"Id"`
	MediaTypes     []string `json:"MediaTypes"`
	Image          string   `json:"Image"`
	Inserted       bool     `json:"Inserted"`
	WriteProtected bool     `json:"WriteProtected"`
	Actions        struct {
		InsertMedia struct {
			Target string `json:"target"`
		} `json:"#VirtualMedia.InsertMedia"`
		EjectMedia struct {
			Target string `json:"target"`
		} `json:"#VirtualMedia.EjectMedia"`
	} `json:"Actions"`
}

func (d *Driver) listRedfishVirtualMedia(ctx context.Context, c *Client, sys *redfishSystem) ([]redfishVirtualMedia, error) {
	mgrPath, err := c.resolveManagerPath(ctx, sys)
	if err != nil {
		return nil, err
	}
	var col collection
	if _, err := c.get(ctx, mgrPath+"/VirtualMedia", &col); err != nil {
		if _, err2 := c.get(ctx, sys.ODataID+"/VirtualMedia", &col); err2 != nil {
			return nil, err
		}
	}
	out := make([]redfishVirtualMedia, 0, len(col.Members))
	for _, m := range col.Members {
		var vm redfishVirtualMedia
		if _, err := c.get(ctx, m.ODataID, &vm); err != nil {
			continue
		}
		if vm.ODataID == "" {
			vm.ODataID = m.ODataID
		}
		out = append(out, vm)
	}
	return out, nil
}

func (d *Driver) ListVirtualMedia(ctx context.Context, ep bmc.Endpoint) ([]domain.VirtualMedia, error) {
	c, sys, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return nil, err
	}
	vms, err := d.listRedfishVirtualMedia(ctx, c, sys)
	if err != nil {
		return nil, err
	}
	out := make([]domain.VirtualMedia, 0)
	for _, vm := range vms {
		if !vm.Inserted || vm.Image == "" {
			continue
		}
		out = append(out, domain.VirtualMedia{
			DeviceType: redfishMediaSlotToDeviceType(vm),
			ImageURL:   vm.Image,
		})
	}
	return out, nil
}

// AttachVirtualMedia mounts imageURL on the target slot and verifies via read-back
// that Inserted==true && Image==imageURL. Retries on silent BMC drops, and triggers
// Dell iDRAC Manager.Reset recovery if virtual media remains wedged.
func (d *Driver) AttachVirtualMedia(ctx context.Context, ep bmc.Endpoint, deviceType, imageURL string) error {
	var lastErr error
	bmcResetAttempted := false

	for attempt := 0; attempt < d.verifyRetries; attempt++ {
		c, sys, _, err := d.getSystem(ctx, ep)
		if err != nil {
			return err
		}
		dell := isIDRAC(ep, sys)
		vms, err := d.listRedfishVirtualMedia(ctx, c, sys)
		if err != nil {
			return err
		}
		slot, ok := selectVirtualMediaSlot(vms, deviceType, dell)
		if !ok {
			return fmt.Errorf("no Redfish VirtualMedia slot matching device_type %q found", deviceType)
		}

		// Dell iDRAC rejects InsertMedia on an already-occupied slot.
		if slot.Inserted {
			ejectTarget := slot.Actions.EjectMedia.Target
			if ejectTarget == "" {
				ejectTarget = slot.ODataID + "/Actions/VirtualMedia.EjectMedia"
			}
			_, _, _ = c.post(ctx, ejectTarget, map[string]any{}, nil)
		}

		insertTarget := slot.Actions.InsertMedia.Target
		if insertTarget == "" {
			insertTarget = slot.ODataID + "/Actions/VirtualMedia.InsertMedia"
		}
		payload := map[string]any{
			"Image":          imageURL,
			"Inserted":       true,
			"WriteProtected": true,
		}
		if _, _, err := c.post(ctx, insertTarget, payload, nil); err != nil {
			lastErr = err
		} else {
			// Read-back verify ("don't trust a BMC that says yes")
			var verified redfishVirtualMedia
			if _, err := c.get(ctx, slot.ODataID, &verified); err == nil && verified.Inserted && verified.Image == imageURL {
				return nil
			}
			lastErr = fmt.Errorf("bmc reported InsertMedia success but read-back shows inserted=%v image=%q (want %q)",
				verified.Inserted, verified.Image, imageURL)
		}

		// Dell iDRAC recovery branch: if virtual media stays wedged before the final attempt,
		// reset the iDRAC manager once and retry.
		if dell && !bmcResetAttempted && attempt == d.verifyRetries-2 && d.verifyRetries >= 3 {
			bmcResetAttempted = true
			_ = d.ResetBMC(ctx, ep)
			continue
		}
		if attempt+1 < d.verifyRetries {
			if err := sleepContext(ctx, d.verifyInterval); err != nil {
				return err
			}
		}
	}
	return lastErr
}

func (d *Driver) DetachVirtualMedia(ctx context.Context, ep bmc.Endpoint, deviceType string) error {
	c, sys, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return err
	}
	dell := isIDRAC(ep, sys)
	vms, err := d.listRedfishVirtualMedia(ctx, c, sys)
	if err != nil {
		return err
	}
	for _, vm := range vms {
		if !vm.Inserted {
			continue
		}
		if deviceType != "" && !slotMatchesDeviceType(vm, deviceType, dell) {
			continue
		}
		ejectTarget := vm.Actions.EjectMedia.Target
		if ejectTarget == "" {
			ejectTarget = vm.ODataID + "/Actions/VirtualMedia.EjectMedia"
		}
		var lastErr error
		for attempt := 0; attempt < d.verifyRetries; attempt++ {
			if _, _, err := c.post(ctx, ejectTarget, map[string]any{}, nil); err != nil {
				lastErr = err
			} else {
				var check redfishVirtualMedia
				if _, err := c.get(ctx, vm.ODataID, &check); err == nil && !check.Inserted {
					lastErr = nil
					break
				}
				lastErr = fmt.Errorf("bmc reported EjectMedia success on %s but media remains inserted", vm.ODataID)
			}
			if attempt+1 < d.verifyRetries {
				if err := sleepContext(ctx, d.verifyInterval); err != nil {
					return err
				}
			}
		}
		if lastErr != nil {
			return lastErr
		}
	}
	return nil
}

type redfishBIOS struct {
	ODataID           string         `json:"@odata.id"`
	AttributeRegistry string         `json:"AttributeRegistry"`
	Attributes        map[string]any `json:"Attributes"`
	RedfishSettings   struct {
		SettingsObject odataID `json:"SettingsObject"`
	} `json:"@Redfish.Settings"`
	Actions struct {
		ResetBios struct {
			Target string `json:"target"`
		} `json:"#Bios.ResetBios"`
	} `json:"Actions"`
}

type redfishRegistryFile struct {
	Location []struct {
		Language string `json:"Language"`
		URI      string `json:"Uri"`
	} `json:"Location"`
}

type redfishAttrRegistry struct {
	RegistryEntries struct {
		Attributes []struct {
			AttributeName string `json:"AttributeName"`
			Type          string `json:"Type"`
			ReadOnly      *bool  `json:"ReadOnly"`
			ResetRequired *bool  `json:"ResetRequired"`
			LowerBound    *int64 `json:"LowerBound"`
			UpperBound    *int64 `json:"UpperBound"`
			MinLength     *int   `json:"MinLength"`
			MaxLength     *int   `json:"MaxLength"`
			Value         []struct {
				ValueName string `json:"ValueName"`
			} `json:"Value"`
		} `json:"Attributes"`
	} `json:"RegistryEntries"`
}

func (d *Driver) GetBIOSSettings(ctx context.Context, ep bmc.Endpoint) ([]domain.BIOSSetting, error) {
	c, sys, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return nil, err
	}
	biosPath := sys.Bios.ODataID
	if biosPath == "" {
		biosPath = sys.ODataID + "/Bios"
	}
	var bios redfishBIOS
	if _, err := c.get(ctx, biosPath, &bios); err != nil {
		return nil, err
	}

	regMeta := d.fetchBIOSRegistry(ctx, c, bios.AttributeRegistry)

	out := make([]domain.BIOSSetting, 0, len(bios.Attributes))
	for k, v := range bios.Attributes {
		setting := domain.BIOSSetting{Name: k, Value: v}
		if meta, ok := regMeta[k]; ok {
			setting.AttributeType = meta.AttributeType
			setting.AllowableValues = meta.AllowableValues
			setting.LowerBound = meta.LowerBound
			setting.UpperBound = meta.UpperBound
			setting.MinLength = meta.MinLength
			setting.MaxLength = meta.MaxLength
			setting.ReadOnly = meta.ReadOnly
			setting.ResetRequired = meta.ResetRequired
		}
		out = append(out, setting)
	}
	return out, nil
}

func (d *Driver) fetchBIOSRegistry(ctx context.Context, c *Client, registryName string) map[string]domain.BIOSSetting {
	if registryName == "" {
		return nil
	}
	var regFile redfishRegistryFile
	regPath := "/redfish/v1/Registries/" + registryName
	if _, err := c.get(ctx, regPath, &regFile); err != nil {
		if _, err2 := c.get(ctx, "/redfish/v1/Systems/System.Embedded.1/Bios/BiosRegistry", &regFile); err2 != nil {
			return nil
		}
	}
	regURI := ""
	for _, loc := range regFile.Location {
		if loc.URI != "" {
			regURI = loc.URI
			if strings.HasPrefix(strings.ToLower(loc.Language), "en") {
				break
			}
		}
	}
	if regURI == "" {
		return nil
	}
	var reg redfishAttrRegistry
	if _, err := c.get(ctx, regURI, &reg); err != nil {
		return nil
	}
	meta := make(map[string]domain.BIOSSetting, len(reg.RegistryEntries.Attributes))
	for _, a := range reg.RegistryEntries.Attributes {
		vals := make([]string, 0, len(a.Value))
		for _, v := range a.Value {
			if v.ValueName != "" {
				vals = append(vals, v.ValueName)
			}
		}
		meta[a.AttributeName] = domain.BIOSSetting{
			Name:            a.AttributeName,
			AttributeType:   a.Type,
			AllowableValues: vals,
			LowerBound:      a.LowerBound,
			UpperBound:      a.UpperBound,
			MinLength:       a.MinLength,
			MaxLength:       a.MaxLength,
			ReadOnly:        a.ReadOnly,
			ResetRequired:   a.ResetRequired,
		}
	}
	return meta
}

func (d *Driver) ApplyBIOSSettings(ctx context.Context, ep bmc.Endpoint, settings map[string]any) (*bmc.JobStatus, error) {
	c, sys, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return nil, err
	}
	biosPath := sys.Bios.ODataID
	if biosPath == "" {
		biosPath = sys.ODataID + "/Bios"
	}
	var bios redfishBIOS
	if _, err := c.get(ctx, biosPath, &bios); err != nil {
		return nil, err
	}
	settingsPath := bios.RedfishSettings.SettingsObject.ODataID
	if settingsPath == "" {
		settingsPath = biosPath + "/Settings"
	}

	body := map[string]any{
		"Attributes": settings,
	}
	if isIDRAC(ep, sys) {
		body["@Redfish.SettingsApplyTime"] = map[string]any{
			"ApplyTime": "OnReset",
		}
	}
	hdr, _, err := c.patch(ctx, settingsPath, body, "", nil)
	if err != nil {
		return nil, err
	}

	if isIDRAC(ep, sys) {
		return d.createIDRACConfigJob(ctx, c, sys, "BIOS.Setup.1-1")
	}
	if loc := hdr.Get("Location"); loc != "" {
		return &bmc.JobStatus{ID: loc, State: "Scheduled", RebootNeed: true}, nil
	}
	return &bmc.JobStatus{ID: "bios-on-reset", State: "Scheduled", RebootNeed: true}, nil
}

func (d *Driver) ResetBIOS(ctx context.Context, ep bmc.Endpoint) (*bmc.JobStatus, error) {
	c, sys, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return nil, err
	}
	biosPath := sys.Bios.ODataID
	if biosPath == "" {
		biosPath = sys.ODataID + "/Bios"
	}
	var bios redfishBIOS
	if _, err := c.get(ctx, biosPath, &bios); err != nil {
		return nil, err
	}
	resetTarget := bios.Actions.ResetBios.Target
	if resetTarget == "" {
		resetTarget = biosPath + "/Actions/Bios.ResetBios"
	}
	if _, _, err := c.post(ctx, resetTarget, map[string]any{}, nil); err != nil {
		return nil, err
	}
	return &bmc.JobStatus{ID: "bios-reset", State: "Completed", Percent: 100, RebootNeed: true}, nil
}

type redfishSoftwareInv struct {
	ID      string `json:"Id"`
	Name    string `json:"Name"`
	Version string `json:"Version"`
}

func (d *Driver) GetFirmwareComponents(ctx context.Context, ep bmc.Endpoint) ([]domain.FirmwareComponent, error) {
	c, _, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return nil, err
	}
	var col collection
	if _, err := c.get(ctx, "/redfish/v1/UpdateService/FirmwareInventory", &col); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out := make([]domain.FirmwareComponent, 0, len(col.Members))
	for _, m := range col.Members {
		// Real Dell iDRAC FirmwareInventory includes Previous-* and Available-* rollback
		// entries alongside Installed-* entries; skip non-installed rollback records.
		baseID := path.Base(m.ODataID)
		if strings.HasPrefix(baseID, "Previous-") || strings.HasPrefix(baseID, "Available-") {
			continue
		}
		var inv redfishSoftwareInv
		if _, err := c.get(ctx, m.ODataID, &inv); err != nil {
			continue
		}
		compName := normalizeFirmwareComponentName(inv.ID, inv.Name)
		out = append(out, domain.FirmwareComponent{
			Component:      compName,
			InitialVersion: inv.Version,
			CurrentVersion: inv.Version,
			CreatedAt:      now,
		})
	}
	return out, nil
}

func (d *Driver) UpdateFirmware(ctx context.Context, ep bmc.Endpoint, imageURL string, targets []string) (*bmc.JobStatus, error) {
	c, _, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"ImageURI": imageURL,
	}
	if len(targets) > 0 {
		payload["Targets"] = targets
	}
	var respObj map[string]any
	hdr, _, err := c.post(ctx, "/redfish/v1/UpdateService/Actions/UpdateService.SimpleUpdate", payload, &respObj)
	if err != nil {
		return nil, err
	}
	jobID := hdr.Get("Location")
	if jobID == "" {
		if id, ok := respObj["@odata.id"].(string); ok {
			jobID = id
		}
	}
	return &bmc.JobStatus{
		ID:         jobID,
		State:      "Running",
		RebootNeed: true,
	}, nil
}

func (d *Driver) ApplyRAIDConfig(ctx context.Context, ep bmc.Endpoint, target map[string]any) (*bmc.JobStatus, error) {
	c, sys, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return nil, err
	}
	storagePath := sys.Storage.ODataID
	if storagePath == "" {
		storagePath = sys.ODataID + "/Storage"
	}
	var col collection
	if _, err := c.get(ctx, storagePath, &col); err != nil {
		return nil, err
	}
	if len(col.Members) == 0 {
		return nil, fmt.Errorf("no Redfish storage controllers found under %s", storagePath)
	}
	controllerPath := col.Members[0].ODataID
	for _, m := range col.Members {
		if strings.Contains(strings.ToUpper(m.ODataID), "RAID") {
			controllerPath = m.ODataID
			break
		}
	}

	payload := map[string]any{
		"Name":     "marto-vol",
		"RAIDType": "RAID1",
	}
	if disks, ok := target["logical_disks"].([]any); ok && len(disks) > 0 {
		if first, ok := disks[0].(map[string]any); ok {
			if lvl, ok := first["raid_level"].(string); ok {
				payload["RAIDType"] = "RAID" + strings.TrimPrefix(strings.ToUpper(lvl), "RAID")
			}
			if name, ok := first["name"].(string); ok && name != "" {
				payload["Name"] = name
			}
		}
	}
	if isIDRAC(ep, sys) {
		payload["@Redfish.OperationApplyTime"] = "OnReset"
	}

	hdr, _, err := c.post(ctx, controllerPath+"/Volumes", payload, nil)
	if err != nil {
		return nil, err
	}
	jobID := hdr.Get("Location")
	if jobID == "" && isIDRAC(ep, sys) {
		return d.createIDRACConfigJob(ctx, c, sys, path.Base(controllerPath))
	}
	return &bmc.JobStatus{ID: jobID, State: "Scheduled", RebootNeed: true}, nil
}

func (d *Driver) DeleteRAIDConfig(ctx context.Context, ep bmc.Endpoint) (*bmc.JobStatus, error) {
	c, sys, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return nil, err
	}
	storagePath := sys.Storage.ODataID
	if storagePath == "" {
		storagePath = sys.ODataID + "/Storage"
	}
	var col collection
	if _, err := c.get(ctx, storagePath, &col); err != nil {
		return nil, err
	}
	for _, m := range col.Members {
		var vols collection
		if _, err := c.get(ctx, m.ODataID+"/Volumes", &vols); err != nil {
			continue
		}
		for _, v := range vols.Members {
			_, _, _ = c.do(ctx, http.MethodDelete, v.ODataID, nil, nil, nil)
		}
	}
	return &bmc.JobStatus{ID: "raid-delete", State: "Completed", Percent: 100}, nil
}

func (d *Driver) createIDRACConfigJob(ctx context.Context, c *Client, sys *redfishSystem, targetFQDD string) (*bmc.JobStatus, error) {
	mgrPath, err := c.resolveManagerPath(ctx, sys)
	if err != nil {
		return nil, err
	}
	// Wait briefly if Dell Lifecycle Controller reports busy/not-ready (prevents SYS051).
	d.waitForIDRACLCReady(ctx, c, mgrPath)

	jobsPath := mgrPath + "/Jobs"
	d.clearStaleIDRACJobs(ctx, c, jobsPath)

	hdr, _, err := c.post(ctx, jobsPath, map[string]any{
		"TargetSettingsURI": sys.ODataID + "/Bios/Settings",
		"RebootJobType":     "GracefulRebootWithForcedShutdown",
		"Target":            targetFQDD,
	}, nil)
	if err != nil {
		return nil, err
	}
	loc := hdr.Get("Location")
	return &bmc.JobStatus{
		ID:         loc,
		State:      string(idrac.JobScheduled),
		RebootNeed: true,
	}, nil
}

// waitForIDRACLCReady polls Dell's Oem.Dell.DellLCService.GetRemoteServicesAPIStatus
// until LCStatus=="Ready". Silently returns if the OEM action is absent (404).
func (d *Driver) waitForIDRACLCReady(ctx context.Context, c *Client, mgrPath string) {
	actionPath := mgrPath + "/Oem/Dell/DellLCService/Actions/DellLCService.GetRemoteServicesAPIStatus"
	for attempt := 0; attempt < d.verifyRetries; attempt++ {
		var resp struct {
			LCStatus string `json:"LCStatus"`
			Status   string `json:"Status"`
		}
		_, code, err := c.post(ctx, actionPath, map[string]any{}, &resp)
		if err != nil {
			if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
				return
			}
		} else if strings.EqualFold(resp.LCStatus, "Ready") || strings.EqualFold(resp.Status, "Ready") {
			return
		}
		if attempt+1 < d.verifyRetries {
			if err := sleepContext(ctx, d.verifyInterval); err != nil {
				return
			}
		}
	}
}

func (d *Driver) clearStaleIDRACJobs(ctx context.Context, c *Client, jobsPath string) {
	var col collection
	if _, err := c.get(ctx, jobsPath, &col); err != nil {
		return
	}
	for _, m := range col.Members {
		var job struct {
			JobState string `json:"JobState"`
		}
		if _, err := c.get(ctx, m.ODataID, &job); err != nil {
			continue
		}
		if job.JobState == string(idrac.JobNew) || job.JobState == string(idrac.JobScheduled) {
			_, _, _ = c.do(ctx, http.MethodDelete, m.ODataID, nil, nil, nil)
		}
	}
}

func (d *Driver) PollJob(ctx context.Context, ep bmc.Endpoint, jobID string) (*bmc.JobStatus, error) {
	c, _, _, err := d.getSystem(ctx, ep)
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if _, err := c.get(ctx, jobID, &raw); err != nil {
		return nil, err
	}
	status := &bmc.JobStatus{ID: jobID}
	if js, ok := raw["JobState"].(string); ok {
		status.State = js
	} else if ts, ok := raw["TaskState"].(string); ok {
		status.State = ts
	}
	if msg, ok := raw["Message"].(string); ok {
		status.Message = msg
	}
	if pct, ok := raw["PercentComplete"].(float64); ok {
		status.Percent = int(pct)
	}
	return status, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func selectVirtualMediaSlot(vms []redfishVirtualMedia, deviceType string, dell bool) (redfishVirtualMedia, bool) {
	for _, vm := range vms {
		if slotMatchesDeviceType(vm, deviceType, dell) {
			return vm, true
		}
	}
	if len(vms) > 0 && (deviceType == "" || deviceType == "cdrom") {
		return vms[0], true
	}
	return redfishVirtualMedia{}, false
}

func slotMatchesDeviceType(vm redfishVirtualMedia, deviceType string, dell bool) bool {
	dt := strings.ToLower(deviceType)
	if dt == "" {
		dt = "cdrom"
	}
	if dell {
		if dt == "cdrom" && strings.EqualFold(vm.ID, idrac.CDSlotID) {
			return true
		}
		if (dt == "floppy" || dt == "disk" || dt == "usb") && strings.EqualFold(vm.ID, idrac.RemovableSlotID) {
			return true
		}
	}
	for _, mt := range vm.MediaTypes {
		m := strings.ToLower(mt)
		if dt == "cdrom" && (m == "cd" || m == "dvd") {
			return true
		}
		if (dt == "floppy" || dt == "usb" || dt == "disk") && (m == "usbstick" || m == "floppy") {
			return true
		}
	}
	return false
}

func redfishMediaSlotToDeviceType(vm redfishVirtualMedia) string {
	for _, mt := range vm.MediaTypes {
		switch strings.ToLower(mt) {
		case "cd", "dvd":
			return "cdrom"
		case "usbstick":
			return "usb"
		case "floppy":
			return "floppy"
		}
	}
	if strings.EqualFold(vm.ID, idrac.RemovableSlotID) {
		return "usb"
	}
	return "cdrom"
}

func ironicTargetToRedfish(target string) string {
	switch strings.ToLower(target) {
	case "cdrom":
		return "Cd"
	case "disk", "hdd":
		return "Hdd"
	case "pxe":
		return "Pxe"
	case "bios":
		return "BiosSetup"
	default:
		return "None"
	}
}

func redfishTargetToIronic(target string) string {
	switch strings.ToLower(target) {
	case "cd":
		return "cdrom"
	case "hdd":
		return "disk"
	case "pxe":
		return "pxe"
	case "biossetup":
		return "bios"
	default:
		return strings.ToLower(target)
	}
}

func ironicModeToRedfish(mode string) string {
	if strings.EqualFold(mode, "bios") || strings.EqualFold(mode, "legacy") {
		return "Legacy"
	}
	return "UEFI"
}

func redfishModeToIronic(mode string) string {
	if strings.EqualFold(mode, "legacy") {
		return "bios"
	}
	if mode == "" {
		return ""
	}
	return "uefi"
}

func normalizeFirmwareComponentName(id, name string) string {
	lower := strings.ToLower(id + " " + name)
	switch {
	case strings.Contains(lower, "bios"):
		return "bios"
	case strings.Contains(lower, "idrac") || strings.Contains(lower, "bmc"):
		return "bmc"
	default:
		if id != "" {
			return strings.ToLower(id)
		}
		return strings.ToLower(name)
	}
}
