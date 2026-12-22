package ramdisk_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oliver-frommel/marto/internal/ramdisk"
)

func TestLoadBootConfigAndPlanNetworkCommands(t *testing.T) {
	tmp := t.TempDir()
	// Synthetic /sys/class/net/eth0/address
	nicDir := filepath.Join(tmp, "sys", "class", "net", "eth0")
	if err := os.MkdirAll(nicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nicDir, "address"), []byte("52:54:00:e8:59:a6\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgFile := filepath.Join(tmp, "config.json")
	raw := `{
		"marto_config_magic": "MARTO_BOOT_CONFIG_V1",
		"node_uuid": "uuid-1234",
		"api_url": "http://[fd00:b0b::10:1]:6385",
		"network_data": {
			"links": [
				{"id": "nic0", "type": "phy", "ethernet_mac_address": "52:54:00:E8:59:A6", "mtu": 9000},
				{"id": "vlan100", "type": "vlan", "vlan_id": 100, "vlan_link": "nic0"}
			],
			"networks": [
				{"id": "net6", "type": "ipv6", "link": "vlan100", "ip_address": "fd00:db8::10", "netmask": "64", "gateway": "fd00:db8::1"},
				{"id": "net4", "type": "ipv4", "link": "nic0", "ip_address": "10.0.10.5", "netmask": "255.255.255.0", "gateway": "10.0.10.1"}
			],
			"services": [
				{"type": "dns", "address": "fd00:db8::53"}
			]
		}
	}`
	if err := os.WriteFile(cfgFile, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := ramdisk.LoadBootConfig(cfgFile)
	if err != nil {
		t.Fatalf("LoadBootConfig: %v", err)
	}
	if cfg.NodeUUID != "uuid-1234" || cfg.APIURL != "http://[fd00:b0b::10:1]:6385" {
		t.Fatalf("unexpected BootConfig: %+v", cfg)
	}

	cmds, dns, err := ramdisk.PlanNetworkCommands(tmp, json.RawMessage(cfg.NetworkData))
	if err != nil {
		t.Fatalf("PlanNetworkCommands: %v", err)
	}
	if len(dns) != 1 || dns[0] != "fd00:db8::53" {
		t.Fatalf("unexpected DNS servers: %v", dns)
	}

	var rendered []string
	for _, c := range cmds {
		rendered = append(rendered, c.Name+" "+strings.Join(c.Args, " "))
	}
	joined := strings.Join(rendered, "\n")
	for _, want := range []string{
		"ip link set dev eth0 mtu 9000 up",
		"ip link add link eth0 name eth0.100 type vlan id 100",
		"ip addr replace fd00:db8::10/64 dev eth0.100",
		"ip -6 route replace default via fd00:db8::1 dev eth0.100",
		"ip addr replace 10.0.10.5/24 dev eth0",
		"ip route replace default via 10.0.10.1 dev eth0",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing planned command %q in:\n%s", want, joined)
		}
	}
}
