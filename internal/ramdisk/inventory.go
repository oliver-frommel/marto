package ramdisk

import (
	"bufio"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Disk represents a discovered physical block device matching Ironic/Metal3 HardwareData schema.
type Disk struct {
	Name        string `json:"name"`
	Model       string `json:"model,omitempty"`
	Size        int64  `json:"size"`
	Rotational  bool   `json:"rotational"`
	WWN         string `json:"wwn,omitempty"`
	Serial      string `json:"serial,omitempty"`
	Vendor      string `json:"vendor,omitempty"`
	HCTL        string `json:"hctl,omitempty"`
	ByPath      string `json:"by_path,omitempty"`
}

// NetworkInterface represents a discovered NIC matching Ironic/Metal3 HardwareData schema.
type NetworkInterface struct {
	Name        string `json:"name"`
	MACAddress  string `json:"mac_address"`
	IPv4Address string `json:"ipv4_address,omitempty"`
	IPv6Address string `json:"ipv6_address,omitempty"`
	HasCarrier  bool   `json:"has_carrier"`
	SpeedMbps   int    `json:"speed_mbps,omitempty"`
	Vendor      string `json:"vendor,omitempty"`
	Product     string `json:"product,omitempty"`
}

// SystemInventory matches the /v1/continue_inspection inventory payload expected by marto & Metal3 BMO.
type SystemInventory struct {
	CPU          map[string]any     `json:"cpu"`
	Memory       map[string]any     `json:"memory"`
	Disks        []Disk             `json:"disks"`
	Interfaces   []NetworkInterface `json:"interfaces"`
	SystemVendor map[string]any     `json:"system_vendor"`
	Boot         map[string]any     `json:"boot"`
	BMCAddress   string             `json:"bmc_address,omitempty"`
}

// Collector gathers Linux hardware inventory from SysRoot (default "/"), allowing
// deterministic testing against synthetic /sys and /proc trees on any OS.
type Collector struct {
	SysRoot string
}

func NewCollector(sysRoot string) *Collector {
	if sysRoot == "" {
		sysRoot = "/"
	}
	return &Collector{SysRoot: sysRoot}
}

func (c *Collector) path(parts ...string) string {
	return filepath.Join(append([]string{c.SysRoot}, parts...)...)
}

func (c *Collector) readTrim(parts ...string) string {
	b, err := os.ReadFile(c.path(parts...))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Collect inspects CPU, memory, DMI vendor info, block devices, NICs, and boot mode.
func (c *Collector) Collect() SystemInventory {
	inv := SystemInventory{
		CPU:          c.collectCPU(),
		Memory:       c.collectMemory(),
		Disks:        c.collectDisks(),
		Interfaces:   c.collectInterfaces(),
		SystemVendor: c.collectSystemVendor(),
		Boot:         c.collectBoot(),
	}
	return inv
}

func (c *Collector) collectCPU() map[string]any {
	arch := runtime.GOARCH
	switch arch {
	case "amd64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	}

	count := 0
	model := ""
	freq := ""
	var flags []string

	if f, err := os.Open(c.path("proc", "cpuinfo")); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := sc.Text()
			k, v, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			switch k {
			case "processor":
				count++
			case "model name", "Model":
				if model == "" {
					model = v
				}
			case "cpu MHz":
				if freq == "" {
					freq = v
				}
			case "flags", "Features":
				if len(flags) == 0 {
					flags = strings.Fields(v)
				}
			}
		}
	}
	if count == 0 {
		count = runtime.NumCPU()
	}

	out := map[string]any{
		"count":        count,
		"architecture": arch,
	}
	if model != "" {
		out["model_name"] = model
	}
	if freq != "" {
		out["frequency"] = freq
	}
	if len(flags) > 0 {
		out["flags"] = flags
	}
	return out
}

func (c *Collector) collectMemory() map[string]any {
	var totalBytes int64
	if f, err := os.Open(c.path("proc", "meminfo")); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "MemTotal:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
						totalBytes = kb * 1024
					}
				}
				break
			}
		}
	}
	return map[string]any{
		"total":       totalBytes,
		"physical_mb": totalBytes / (1024 * 1024),
	}
}

func (c *Collector) collectDisks() []Disk {
	entries, err := os.ReadDir(c.path("sys", "block"))
	if err != nil {
		return []Disk{}
	}
	disks := make([]Disk, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if isIgnoredBlockDevice(name) {
			continue
		}
		sizeSectorsStr := c.readTrim("sys", "block", name, "size")
		sectors, err := strconv.ParseInt(sizeSectorsStr, 10, 64)
		if err != nil || sectors <= 0 {
			continue
		}
		rotational := c.readTrim("sys", "block", name, "queue", "rotational") == "1"
		d := Disk{
			Name:       "/dev/" + name,
			Size:       sectors * 512,
			Rotational: rotational,
			Model:      c.readTrim("sys", "block", name, "device", "model"),
			Vendor:     c.readTrim("sys", "block", name, "device", "vendor"),
			Serial:     c.readTrim("sys", "block", name, "device", "serial"),
			WWN:        c.readTrim("sys", "block", name, "device", "wwid"),
		}
		if target, err := os.Readlink(c.path("sys", "block", name, "device")); err == nil {
			base := filepath.Base(target)
			if strings.Count(base, ":") == 3 {
				d.HCTL = base
			}
		}
		disks = append(disks, d)
	}
	return disks
}

func isIgnoredBlockDevice(name string) bool {
	for _, prefix := range []string{"loop", "ram", "sr", "dm-", "md", "zram"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func (c *Collector) collectInterfaces() []NetworkInterface {
	// If testing against a synthetic sysRoot, read /sys/class/net directly.
	if c.SysRoot != "/" {
		return c.collectInterfacesFromSysfs()
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return c.collectInterfacesFromSysfs()
	}
	out := make([]NetworkInterface, 0, len(ifaces))
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || len(iface.HardwareAddr) == 0 {
			continue
		}
		ni := NetworkInterface{
			Name:       iface.Name,
			MACAddress: strings.ToLower(iface.HardwareAddr.String()),
			HasCarrier: c.readTrim("sys", "class", "net", iface.Name, "carrier") == "1" || (iface.Flags&net.FlagUp != 0),
			Vendor:     c.readTrim("sys", "class", "net", iface.Name, "device", "vendor"),
			Product:    c.readTrim("sys", "class", "net", iface.Name, "device", "device"),
		}
		if sp, err := strconv.Atoi(c.readTrim("sys", "class", "net", iface.Name, "speed")); err == nil && sp > 0 {
			ni.SpeedMbps = sp
		}
		if addrs, err := iface.Addrs(); err == nil {
			for _, a := range addrs {
				ipNet, ok := a.(*net.IPNet)
				if !ok {
					continue
				}
				if ip4 := ipNet.IP.To4(); ip4 != nil && ni.IPv4Address == "" {
					ni.IPv4Address = ip4.String()
				} else if ipNet.IP.To4() == nil && !ipNet.IP.IsLinkLocalUnicast() && ni.IPv6Address == "" {
					ni.IPv6Address = ipNet.IP.String()
				}
			}
		}
		out = append(out, ni)
	}
	return out
}

func (c *Collector) collectInterfacesFromSysfs() []NetworkInterface {
	entries, err := os.ReadDir(c.path("sys", "class", "net"))
	if err != nil {
		return []NetworkInterface{}
	}
	out := make([]NetworkInterface, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if name == "lo" {
			continue
		}
		mac := strings.ToLower(c.readTrim("sys", "class", "net", name, "address"))
		if mac == "" || mac == "00:00:00:00:00:00" {
			continue
		}
		ni := NetworkInterface{
			Name:       name,
			MACAddress: mac,
			HasCarrier: c.readTrim("sys", "class", "net", name, "carrier") == "1",
			Vendor:     c.readTrim("sys", "class", "net", name, "device", "vendor"),
			Product:    c.readTrim("sys", "class", "net", name, "device", "device"),
		}
		if sp, err := strconv.Atoi(c.readTrim("sys", "class", "net", name, "speed")); err == nil && sp > 0 {
			ni.SpeedMbps = sp
		}
		out = append(out, ni)
	}
	return out
}

func (c *Collector) collectSystemVendor() map[string]any {
	return map[string]any{
		"manufacturer":  c.readTrim("sys", "class", "dmi", "id", "sys_vendor"),
		"product_name":  c.readTrim("sys", "class", "dmi", "id", "product_name"),
		"serial_number": c.readTrim("sys", "class", "dmi", "id", "product_serial"),
		"firmware": map[string]any{
			"version": c.readTrim("sys", "class", "dmi", "id", "bios_version"),
		},
	}
}

func (c *Collector) collectBoot() map[string]any {
	mode := "bios"
	if _, err := os.Stat(c.path("sys", "firmware", "efi")); err == nil {
		mode = "uefi"
	}
	return map[string]any{
		"current_boot_mode": mode,
	}
}

// ParseKernelCmdline reads key=value pairs from /proc/cmdline (e.g. ipa-api-url=...).
func ParseKernelCmdline(cmdlinePath string) map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile(cmdlinePath)
	if err != nil {
		return out
	}
	for _, field := range strings.Fields(string(b)) {
		if k, v, ok := strings.Cut(field, "="); ok {
			out[k] = v
		} else {
			out[field] = "true"
		}
	}
	return out
}
