package redfish

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"strings"

	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/domain"
)

type redfishSystemInspect struct {
	ODataID          string `json:"@odata.id"`
	ID               string `json:"Id"`
	Name             string `json:"Name"`
	Manufacturer     string `json:"Manufacturer"`
	Model            string `json:"Model"`
	SerialNumber     string `json:"SerialNumber"`
	HostName         string `json:"HostName"`
	BiosVersion      string `json:"BiosVersion"`
	UUID             string `json:"UUID"`
	ProcessorSummary struct {
		Count                 int    `json:"Count"`
		CoreCount             int    `json:"CoreCount"`
		LogicalProcessorCount int    `json:"LogicalProcessorCount"`
		Model                 string `json:"Model"`
		Architecture          string `json:"Architecture"`
	} `json:"ProcessorSummary"`
	MemorySummary struct {
		TotalSystemMemoryGiB float64 `json:"TotalSystemMemoryGiB"`
	} `json:"MemorySummary"`
	Boot struct {
		BootSourceOverrideMode string `json:"BootSourceOverrideMode"`
	} `json:"Boot"`
	Processors         odataID `json:"Processors"`
	Memory             odataID `json:"Memory"`
	EthernetInterfaces odataID `json:"EthernetInterfaces"`
	Storage            odataID `json:"Storage"`
	SimpleStorage      odataID `json:"SimpleStorage"`
}

type redfishStatus struct {
	State  string `json:"State"`
	Health string `json:"Health"`
}

type redfishProcessor struct {
	ID                    string        `json:"Id"`
	Model                 string        `json:"Model"`
	Manufacturer          string        `json:"Manufacturer"`
	ProcessorArchitecture string        `json:"ProcessorArchitecture"`
	InstructionSet        string        `json:"InstructionSet"`
	TotalCores            int           `json:"TotalCores"`
	TotalThreads          int           `json:"TotalThreads"`
	MaxSpeedMHz           int           `json:"MaxSpeedMHz"`
	Status                redfishStatus `json:"Status"`
}

type redfishMemoryDIMM struct {
	ID          string        `json:"Id"`
	CapacityMiB int           `json:"CapacityMiB"`
	Status      redfishStatus `json:"Status"`
}

type redfishEthernetInterface struct {
	ID                  string        `json:"Id"`
	Name                string        `json:"Name"`
	MACAddress          string        `json:"MACAddress"`
	PermanentMACAddress string        `json:"PermanentMACAddress"`
	SpeedMbps           int           `json:"SpeedMbps"`
	LinkStatus          string        `json:"LinkStatus"`
	InterfaceEnabled    *bool         `json:"InterfaceEnabled"`
	Status              redfishStatus `json:"Status"`
	IPv4Addresses       []struct {
		Address string `json:"Address"`
	} `json:"IPv4Addresses"`
	IPv6Addresses []struct {
		Address string `json:"Address"`
	} `json:"IPv6Addresses"`
}

type redfishStorageController struct {
	ID      string    `json:"Id"`
	Name    string    `json:"Name"`
	Drives  []odataID `json:"Drives"`
	Volumes odataID   `json:"Volumes"`
}

type redfishDrive struct {
	ID               string        `json:"Id"`
	Name             string        `json:"Name"`
	CapacityBytes    int64         `json:"CapacityBytes"`
	Model            string        `json:"Model"`
	Manufacturer     string        `json:"Manufacturer"`
	SerialNumber     string        `json:"SerialNumber"`
	MediaType        string        `json:"MediaType"`
	Protocol         string        `json:"Protocol"`
	RotationSpeedRPM int           `json:"RotationSpeedRPM"`
	Status           redfishStatus `json:"Status"`
	Identifiers      []struct {
		DurableName       string `json:"DurableName"`
		DurableNameFormat string `json:"DurableNameFormat"`
	} `json:"Identifiers"`
}

type redfishVolume struct {
	ID            string        `json:"Id"`
	Name          string        `json:"Name"`
	CapacityBytes int64         `json:"CapacityBytes"`
	RAIDType      string        `json:"RAIDType"`
	Status        redfishStatus `json:"Status"`
}

type redfishSimpleStorage struct {
	ID      string `json:"Id"`
	Name    string `json:"Name"`
	Devices []struct {
		Name          string        `json:"Name"`
		Manufacturer  string        `json:"Manufacturer"`
		Model         string        `json:"Model"`
		CapacityBytes int64         `json:"CapacityBytes"`
		Status        redfishStatus `json:"Status"`
	} `json:"Devices"`
}

// InspectHardware gathers out-of-band hardware inventory directly over Redfish
// (supporting Metal3 BMO `inspectionMode: fast` / `inspect_interface: redfish|idrac-redfish`)
// without booting a ramdisk. Missing sub-collections are tolerated so both full
// Dell PowerEdge iDRACs and minimal Redfish BMCs (such as qemu-bmc) succeed cleanly.
func (d *Driver) InspectHardware(ctx context.Context, ep bmc.Endpoint) (*domain.Inventory, error) {
	c, err := d.newClient(ep)
	if err != nil {
		return nil, err
	}
	sysPath, err := c.resolveSystemPath(ctx)
	if err != nil {
		return nil, err
	}
	var sys redfishSystemInspect
	if _, err := c.get(ctx, sysPath, &sys); err != nil {
		return nil, err
	}
	if sys.ODataID == "" {
		sys.ODataID = sysPath
	}

	// 1. Processors
	cpuCount, cpuModel, cpuArch, cpuFreqMHz := d.inspectProcessors(ctx, c, &sys)

	// 2. Memory
	physicalMiB := d.inspectMemory(ctx, c, &sys)

	// 3. Network Interfaces
	interfaces, allIfaces, validIfaces, macs := d.inspectEthernetInterfaces(ctx, c, &sys)

	// 4. Storage (Drives, Volumes fallback, SimpleStorage fallback)
	disks := d.inspectStorage(ctx, c, &sys)

	// 5. Boot mode & BMC address
	bootMode := redfishModeToIronic(sys.Boot.BootSourceOverrideMode)
	bmcHost := c.baseURL
	if u, err := url.Parse(c.baseURL); err == nil && u.Hostname() != "" {
		bmcHost = u.Hostname()
	}

	cpuObj := map[string]any{
		"architecture": cpuArch,
		"count":        cpuCount,
		"model_name":   cpuModel,
		"flags":        []string{},
	}
	if cpuFreqMHz > 0 {
		cpuObj["frequency"] = fmt.Sprintf("%d", cpuFreqMHz)
	}

	invMap := map[string]any{
		"bmc_address": bmcHost,
		"hostname":    sys.HostName,
		"boot": map[string]any{
			"current_boot_mode": bootMode,
		},
		"cpu": cpuObj,
		"memory": map[string]any{
			"physical_mb": physicalMiB,
			"total":       int64(physicalMiB) * 1024 * 1024,
		},
		"interfaces": interfaces,
		"disks":      disks,
		"system_vendor": map[string]any{
			"manufacturer":  sys.Manufacturer,
			"product_name":  sys.Model,
			"serial_number": sys.SerialNumber,
			"firmware": map[string]any{
				"vendor":     sys.Manufacturer,
				"version":    sys.BiosVersion,
				"build_date": "",
			},
		},
	}

	pluginData := map[string]any{
		"all_interfaces":   allIfaces,
		"valid_interfaces": validIfaces,
		"macs":             macs,
		"configuration": map[string]any{
			"collectors": []string{"redfish-oob"},
			"managers": []map[string]any{
				{"name": "marto-redfish", "version": "1.0"},
			},
		},
	}

	return &domain.Inventory{
		Inventory:  invMap,
		PluginData: pluginData,
	}, nil
}

func (d *Driver) inspectProcessors(ctx context.Context, c *Client, sys *redfishSystemInspect) (count int, model, arch string, freqMHz int) {
	procPath := sys.Processors.ODataID
	if procPath == "" {
		procPath = sys.ODataID + "/Processors"
	}
	var col collection
	if _, err := c.get(ctx, procPath, &col); err == nil {
		for _, m := range col.Members {
			if m.ODataID == "" {
				continue
			}
			var p redfishProcessor
			if _, err := c.get(ctx, m.ODataID, &p); err != nil {
				continue
			}
			if strings.EqualFold(p.Status.State, "Absent") {
				continue
			}
			switch {
			case p.TotalThreads > 0:
				count += p.TotalThreads
			case p.TotalCores > 0:
				count += p.TotalCores
			default:
				count++
			}
			if model == "" && strings.TrimSpace(p.Model) != "" {
				model = strings.TrimSpace(p.Model)
			}
			if freqMHz == 0 && p.MaxSpeedMHz > 0 {
				freqMHz = p.MaxSpeedMHz
			}
			if arch == "" {
				arch = normalizeRedfishArch(p.InstructionSet, p.ProcessorArchitecture)
			}
		}
	}

	if count == 0 {
		switch {
		case sys.ProcessorSummary.LogicalProcessorCount > 0:
			count = sys.ProcessorSummary.LogicalProcessorCount
		case sys.ProcessorSummary.CoreCount > 0:
			count = sys.ProcessorSummary.CoreCount
		case sys.ProcessorSummary.Count > 0:
			count = sys.ProcessorSummary.Count
		}
	}
	if model == "" {
		model = strings.TrimSpace(sys.ProcessorSummary.Model)
	}
	if arch == "" {
		arch = normalizeRedfishArch(sys.ProcessorSummary.Architecture, "")
	}
	return count, model, arch, freqMHz
}

func (d *Driver) inspectMemory(ctx context.Context, c *Client, sys *redfishSystemInspect) int {
	memPath := sys.Memory.ODataID
	if memPath == "" {
		memPath = sys.ODataID + "/Memory"
	}
	totalMiB := 0
	var col collection
	if _, err := c.get(ctx, memPath, &col); err == nil {
		for _, m := range col.Members {
			if m.ODataID == "" {
				continue
			}
			var dimm redfishMemoryDIMM
			if _, err := c.get(ctx, m.ODataID, &dimm); err != nil {
				continue
			}
			if strings.EqualFold(dimm.Status.State, "Absent") || dimm.CapacityMiB <= 0 {
				continue
			}
			totalMiB += dimm.CapacityMiB
		}
	}
	if totalMiB == 0 && sys.MemorySummary.TotalSystemMemoryGiB > 0 {
		totalMiB = int(math.Round(sys.MemorySummary.TotalSystemMemoryGiB * 1024))
	}
	return totalMiB
}

func (d *Driver) inspectEthernetInterfaces(ctx context.Context, c *Client, sys *redfishSystemInspect) (
	interfaces []any,
	allIfaces map[string]any,
	validIfaces map[string]any,
	macs []string,
) {
	interfaces = make([]any, 0)
	allIfaces = make(map[string]any)
	validIfaces = make(map[string]any)
	macs = make([]string, 0)

	ethPath := sys.EthernetInterfaces.ODataID
	if ethPath == "" {
		ethPath = sys.ODataID + "/EthernetInterfaces"
	}
	var col collection
	if _, err := c.get(ctx, ethPath, &col); err != nil {
		return interfaces, allIfaces, validIfaces, macs
	}

	seenMAC := make(map[string]bool)
	for _, m := range col.Members {
		if m.ODataID == "" {
			continue
		}
		var nic redfishEthernetInterface
		if _, err := c.get(ctx, m.ODataID, &nic); err != nil {
			continue
		}
		if strings.EqualFold(nic.Status.State, "Absent") {
			continue
		}
		mac := strings.ToLower(strings.TrimSpace(nic.MACAddress))
		if mac == "" {
			mac = strings.ToLower(strings.TrimSpace(nic.PermanentMACAddress))
		}
		if mac == "" || mac == "00:00:00:00:00:00" || seenMAC[mac] {
			continue
		}
		seenMAC[mac] = true

		name := strings.TrimSpace(nic.ID)
		if name == "" {
			name = strings.TrimSpace(nic.Name)
		}
		if name == "" {
			name = mac
		}
		ipv4 := ""
		if len(nic.IPv4Addresses) > 0 {
			ipv4 = strings.TrimSpace(nic.IPv4Addresses[0].Address)
		}
		ipv6 := ""
		if len(nic.IPv6Addresses) > 0 {
			ipv6 = strings.TrimSpace(nic.IPv6Addresses[0].Address)
		}
		hasCarrier := strings.EqualFold(nic.LinkStatus, "LinkUp")

		entry := map[string]any{
			"name":         name,
			"mac_address":  mac,
			"ipv4_address": ipv4,
			"ipv6_address": ipv6,
			"speed_mbps":   nic.SpeedMbps,
			"has_carrier":  hasCarrier,
		}
		interfaces = append(interfaces, entry)
		macs = append(macs, mac)

		proc := map[string]any{
			"name":         name,
			"mac_address":  mac,
			"ipv4_address": ipv4,
			"ipv6_address": ipv6,
			"speed_mbps":   nic.SpeedMbps,
			"has_carrier":  hasCarrier,
			"pxe_enabled":  false,
		}
		allIfaces[name] = proc
		if nic.InterfaceEnabled == nil || *nic.InterfaceEnabled {
			validIfaces[name] = proc
		}
	}
	return interfaces, allIfaces, validIfaces, macs
}

func (d *Driver) inspectStorage(ctx context.Context, c *Client, sys *redfishSystemInspect) []any {
	disks := make([]any, 0)

	storagePath := sys.Storage.ODataID
	if storagePath == "" {
		storagePath = sys.ODataID + "/Storage"
	}
	var col collection
	if _, err := c.get(ctx, storagePath, &col); err == nil {
		for _, m := range col.Members {
			if m.ODataID == "" {
				continue
			}
			var ctrl redfishStorageController
			if _, err := c.get(ctx, m.ODataID, &ctrl); err != nil {
				continue
			}
			ctrlDisks := 0
			for _, drvRef := range ctrl.Drives {
				if drvRef.ODataID == "" {
					continue
				}
				var drv redfishDrive
				if _, err := c.get(ctx, drvRef.ODataID, &drv); err != nil {
					continue
				}
				if strings.EqualFold(drv.Status.State, "Absent") || drv.CapacityBytes <= 0 {
					continue
				}
				name := strings.TrimSpace(drv.ID)
				if name == "" {
					name = strings.TrimSpace(drv.Name)
				}
				rotational := strings.EqualFold(drv.MediaType, "HDD") || drv.RotationSpeedRPM > 0
				wwn := ""
				for _, id := range drv.Identifiers {
					fmtUpper := strings.ToUpper(id.DurableNameFormat)
					if id.DurableName != "" && (strings.Contains(fmtUpper, "NAA") || strings.Contains(fmtUpper, "EUI") || strings.Contains(fmtUpper, "NGUID")) {
						wwn = id.DurableName
						break
					}
				}
				disks = append(disks, map[string]any{
					"name":       name,
					"size":       drv.CapacityBytes,
					"rotational": rotational,
					"model":      strings.TrimSpace(drv.Model),
					"vendor":     strings.TrimSpace(drv.Manufacturer),
					"serial":     strings.TrimSpace(drv.SerialNumber),
					"wwn":        wwn,
				})
				ctrlDisks++
			}
			// Fallback to virtual Volumes if controller exposes volumes without physical Drives.
			if ctrlDisks == 0 && ctrl.Volumes.ODataID != "" {
				var vcol collection
				if _, err := c.get(ctx, ctrl.Volumes.ODataID, &vcol); err == nil {
					for _, vref := range vcol.Members {
						var vol redfishVolume
						if _, err := c.get(ctx, vref.ODataID, &vol); err != nil {
							continue
						}
						if strings.EqualFold(vol.Status.State, "Absent") || vol.CapacityBytes <= 0 {
							continue
						}
						name := strings.TrimSpace(vol.ID)
						if name == "" {
							name = strings.TrimSpace(vol.Name)
						}
						disks = append(disks, map[string]any{
							"name":       name,
							"size":       vol.CapacityBytes,
							"rotational": false,
							"model":      strings.TrimSpace(vol.RAIDType),
						})
					}
				}
			}
		}
	}

	if len(disks) == 0 {
		ssPath := sys.SimpleStorage.ODataID
		if ssPath == "" {
			ssPath = sys.ODataID + "/SimpleStorage"
		}
		var ssCol collection
		if _, err := c.get(ctx, ssPath, &ssCol); err == nil {
			for _, m := range ssCol.Members {
				if m.ODataID == "" {
					continue
				}
				var ss redfishSimpleStorage
				if _, err := c.get(ctx, m.ODataID, &ss); err != nil {
					continue
				}
				for i, dev := range ss.Devices {
					if strings.EqualFold(dev.Status.State, "Absent") || dev.CapacityBytes <= 0 {
						continue
					}
					name := strings.TrimSpace(dev.Name)
					if name == "" {
						name = fmt.Sprintf("%s-%d", ss.ID, i)
					}
					disks = append(disks, map[string]any{
						"name":       name,
						"size":       dev.CapacityBytes,
						"rotational": false,
						"model":      strings.TrimSpace(dev.Model),
						"vendor":     strings.TrimSpace(dev.Manufacturer),
					})
				}
			}
		}
	}

	return disks
}

func normalizeRedfishArch(instructionSet, procArch string) string {
	for _, raw := range []string{instructionSet, procArch} {
		s := strings.ToLower(strings.TrimSpace(raw))
		switch s {
		case "x86-64", "x86_64", "amd64", "x86":
			return "x86_64"
		case "arm-a64", "aarch64", "arm64", "arm":
			return "aarch64"
		case "ppc64le", "power", "powerpc":
			return "ppc64le"
		case "riscv64", "risc-v":
			return "riscv64"
		}
	}
	return ""
}
