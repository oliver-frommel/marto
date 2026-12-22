package ramdisk

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// BootConfig matches the per-node JSON patched into /marto/config.json inside marto-agent.iso.
type BootConfig struct {
	Magic       string          `json:"marto_config_magic"`
	NodeUUID    string          `json:"node_uuid,omitempty"`
	APIURL      string          `json:"api_url,omitempty"`
	KernelArgs  []string        `json:"kernel_args,omitempty"`
	CACertPEM   string          `json:"ca_cert_pem,omitempty"`
	NetworkData json.RawMessage `json:"network_data,omitempty"`
}

// LoadBootConfig reads and parses /run/marto/config.json (or a custom path).
// Missing files return (nil, nil).
func LoadBootConfig(path string) (*BootConfig, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var cfg BootConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse boot config %q: %w", path, err)
	}
	return &cfg, nil
}

// NetworkData models OpenStack / Metal3 network_data.json for zero-DHCP static networking.
type NetworkData struct {
	Links    []NetworkLink    `json:"links"`
	Networks []NetworkEntry   `json:"networks"`
	Services []NetworkService `json:"services"`
}

type NetworkLink struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	MACAddress string `json:"ethernet_mac_address"`
	VLANID     int    `json:"vlan_id,omitempty"`
	VLANLink   string `json:"vlan_link,omitempty"`
	MTU        int    `json:"mtu,omitempty"`
}

type NetworkEntry struct {
	ID        string         `json:"id"`
	Type      string         `json:"type"` // "ipv4", "ipv6", "ipv4_dhcp", "ipv6_slaac"
	Link      string         `json:"link"`
	IPAddress string         `json:"ip_address"`
	Netmask   string         `json:"netmask"`
	Gateway   string         `json:"gateway"`
	Routes    []NetworkRoute `json:"routes"`
}

type NetworkRoute struct {
	Network string `json:"network"`
	Netmask string `json:"netmask"`
	Gateway string `json:"gateway"`
}

type NetworkService struct {
	Type    string `json:"type"` // "dns"
	Address string `json:"address"`
}

// NetworkCommand represents an `ip` command planned or executed for static network_data.json.
type NetworkCommand struct {
	Name string
	Args []string
}

// PlanNetworkCommands translates OpenStack network_data.json into concrete Linux
// `ip` commands by matching ethernet_mac_address against sysRoot/sys/class/net/*.
func PlanNetworkCommands(sysRoot string, raw json.RawMessage) ([]NetworkCommand, []string, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	var nd NetworkData
	if err := json.Unmarshal(raw, &nd); err != nil {
		return nil, nil, fmt.Errorf("parse network_data.json: %w", err)
	}
	if sysRoot == "" {
		sysRoot = "/"
	}

	macToDev := discoverNICsByMAC(sysRoot)
	linkToDev := make(map[string]string, len(nd.Links))
	var cmds []NetworkCommand

	// 1. Resolve physical links and bring them up.
	for _, l := range nd.Links {
		if l.MACAddress == "" {
			continue
		}
		dev, ok := macToDev[strings.ToLower(strings.TrimSpace(l.MACAddress))]
		if !ok {
			continue
		}
		linkToDev[l.ID] = dev
		if l.MTU > 0 {
			cmds = append(cmds, NetworkCommand{Name: "ip", Args: []string{"link", "set", "dev", dev, "mtu", fmt.Sprintf("%d", l.MTU), "up"}})
		} else {
			cmds = append(cmds, NetworkCommand{Name: "ip", Args: []string{"link", "set", "dev", dev, "up"}})
		}
	}

	// 2. Create VLAN sub-interfaces if declared.
	for _, l := range nd.Links {
		if l.Type != "vlan" || l.VLANID <= 0 || l.VLANLink == "" {
			continue
		}
		parent, ok := linkToDev[l.VLANLink]
		if !ok {
			continue
		}
		vlanDev := fmt.Sprintf("%s.%d", parent, l.VLANID)
		linkToDev[l.ID] = vlanDev
		cmds = append(cmds,
			NetworkCommand{Name: "ip", Args: []string{"link", "add", "link", parent, "name", vlanDev, "type", "vlan", "id", fmt.Sprintf("%d", l.VLANID)}},
			NetworkCommand{Name: "ip", Args: []string{"link", "set", "dev", vlanDev, "up"}},
		)
	}

	// 3. Assign static IPv4/IPv6 addresses and routes.
	for _, nw := range nd.Networks {
		dev, ok := linkToDev[nw.Link]
		if !ok {
			continue
		}
		t := strings.ToLower(strings.TrimSpace(nw.Type))
		if t != "ipv4" && t != "ipv6" {
			continue
		}
		cidr, err := formatCIDR(nw.IPAddress, nw.Netmask)
		if err != nil {
			return nil, nil, fmt.Errorf("network %q address: %w", nw.ID, err)
		}
		cmds = append(cmds, NetworkCommand{Name: "ip", Args: []string{"addr", "replace", cidr, "dev", dev}})
		if nw.Gateway != "" {
			if t == "ipv6" {
				cmds = append(cmds, NetworkCommand{Name: "ip", Args: []string{"-6", "route", "replace", "default", "via", nw.Gateway, "dev", dev}})
			} else {
				cmds = append(cmds, NetworkCommand{Name: "ip", Args: []string{"route", "replace", "default", "via", nw.Gateway, "dev", dev}})
			}
		}
		for _, rt := range nw.Routes {
			if rt.Gateway == "" {
				continue
			}
			dest := "default"
			if rt.Network != "" && rt.Network != "0.0.0.0" && rt.Network != "::" {
				c, err := formatCIDR(rt.Network, rt.Netmask)
				if err != nil {
					continue
				}
				dest = c
			}
			if t == "ipv6" || strings.Contains(rt.Gateway, ":") {
				cmds = append(cmds, NetworkCommand{Name: "ip", Args: []string{"-6", "route", "replace", dest, "via", rt.Gateway, "dev", dev}})
			} else {
				cmds = append(cmds, NetworkCommand{Name: "ip", Args: []string{"route", "replace", dest, "via", rt.Gateway, "dev", dev}})
			}
		}
	}

	var dnsServers []string
	for _, svc := range nd.Services {
		if strings.EqualFold(svc.Type, "dns") && strings.TrimSpace(svc.Address) != "" {
			dnsServers = append(dnsServers, strings.TrimSpace(svc.Address))
		}
	}
	return cmds, dnsServers, nil
}

// ApplyNetworkData configures static IPv4/IPv6 networking from network_data.json.
func ApplyNetworkData(sysRoot string, raw json.RawMessage) error {
	cmds, dns, err := PlanNetworkCommands(sysRoot, raw)
	if err != nil {
		return err
	}
	for _, c := range cmds {
		if out, err := exec.Command(c.Name, c.Args...).CombinedOutput(); err != nil {
			return fmt.Errorf("%s %s: %w (%s)", c.Name, strings.Join(c.Args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	if len(dns) > 0 {
		var b strings.Builder
		for _, s := range dns {
			fmt.Fprintf(&b, "nameserver %s\n", s)
		}
		_ = os.WriteFile("/etc/resolv.conf", []byte(b.String()), 0o644)
	}
	return nil
}

func discoverNICsByMAC(sysRoot string) map[string]string {
	out := make(map[string]string)
	entries, err := os.ReadDir(filepath.Join(sysRoot, "sys", "class", "net"))
	if err != nil {
		return out
	}
	for _, e := range entries {
		name := e.Name()
		if name == "lo" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(sysRoot, "sys", "class", "net", name, "address"))
		if err != nil {
			continue
		}
		mac := strings.ToLower(strings.TrimSpace(string(raw)))
		if mac != "" && mac != "00:00:00:00:00:00" {
			out[mac] = name
		}
	}
	return out
}

func formatCIDR(addr, netmask string) (string, error) {
	addr = strings.TrimSpace(addr)
	if strings.Contains(addr, "/") {
		return addr, nil
	}
	ip := net.ParseIP(addr)
	if ip == nil {
		return "", fmt.Errorf("invalid IP address %q", addr)
	}
	netmask = strings.TrimSpace(netmask)
	if netmask == "" {
		if ip.To4() != nil {
			return addr + "/32", nil
		}
		return addr + "/128", nil
	}
	// Accept prefix length like "24" or "64" as well as dotted IPv4 mask like "255.255.255.0".
	if !strings.Contains(netmask, ".") && !strings.Contains(netmask, ":") {
		return addr + "/" + netmask, nil
	}
	maskIP := net.ParseIP(netmask)
	if maskIP == nil {
		return "", fmt.Errorf("invalid netmask %q", netmask)
	}
	var mask net.IPMask
	if m4 := maskIP.To4(); m4 != nil {
		mask = net.IPMask(m4)
	} else {
		mask = net.IPMask(maskIP)
	}
	ones, _ := mask.Size()
	return fmt.Sprintf("%s/%d", addr, ones), nil
}
