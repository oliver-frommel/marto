package ramdisk_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/oliver-frommel/marto/internal/ramdisk"
)

type bytesRT struct{ body []byte }

func (b bytesRT) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(b.body)),
		Header:     make(http.Header),
	}, nil
}

func writeFile(t *testing.T, root string, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCollectorSyntheticLinuxSysfs(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "proc/cpuinfo", "processor : 0\nmodel name : AMD EPYC 9554\nprocessor : 1\nmodel name : AMD EPYC 9554\n")
	writeFile(t, root, "proc/meminfo", "MemTotal:       268435456 kB\n")
	writeFile(t, root, "sys/class/dmi/id/sys_vendor", "Dell Inc.\n")
	writeFile(t, root, "sys/class/dmi/id/product_name", "PowerEdge R650\n")
	writeFile(t, root, "sys/class/dmi/id/bios_version", "2.18.0\n")
	if err := os.MkdirAll(filepath.Join(root, "sys/firmware/efi"), 0o755); err != nil {
		t.Fatal(err)
	}

	// NVMe disk (960 GB, non-rotational) + ignored loop0
	writeFile(t, root, "sys/block/nvme0n1/size", "1875385008\n")
	writeFile(t, root, "sys/block/nvme0n1/queue/rotational", "0\n")
	writeFile(t, root, "sys/block/nvme0n1/device/model", "Dell Ent NVMe CM6\n")
	writeFile(t, root, "sys/block/nvme0n1/device/wwid", "eui.0025388a11000001\n")
	writeFile(t, root, "sys/block/loop0/size", "1024\n")

	// NIC eno1
	writeFile(t, root, "sys/class/net/eno1/address", "AA:BB:CC:DD:EE:01\n")
	writeFile(t, root, "sys/class/net/eno1/carrier", "1\n")
	writeFile(t, root, "sys/class/net/eno1/speed", "25000\n")

	inv := ramdisk.NewCollector(root).Collect()
	if inv.CPU["count"] != 2 || inv.CPU["model_name"] != "AMD EPYC 9554" {
		t.Fatalf("unexpected CPU: %+v", inv.CPU)
	}
	if inv.Memory["physical_mb"] != int64(262144) {
		t.Fatalf("unexpected Memory: %+v", inv.Memory)
	}
	if inv.Boot["current_boot_mode"] != "uefi" {
		t.Fatalf("expected uefi boot mode, got %+v", inv.Boot)
	}
	if len(inv.Disks) != 1 || inv.Disks[0].Name != "/dev/nvme0n1" || inv.Disks[0].Rotational {
		t.Fatalf("unexpected disks: %+v", inv.Disks)
	}
	if len(inv.Interfaces) != 1 || inv.Interfaces[0].MACAddress != "aa:bb:cc:dd:ee:01" || inv.Interfaces[0].SpeedMbps != 25000 {
		t.Fatalf("unexpected interfaces: %+v", inv.Interfaces)
	}
}

func TestSelectRootDeviceHints(t *testing.T) {
	disks := []ramdisk.Disk{
		{Name: "/dev/sda", Size: 2000 << 30, Rotational: true, Model: "ST2000NM", HCTL: "0:2:0:0"},
		{Name: "/dev/nvme0n1", Size: 960 << 30, Rotational: false, Model: "Dell NVMe CM6", WWN: "eui.111"},
		{Name: "/dev/nvme1n1", Size: 480 << 30, Rotational: false, Model: "Dell NVMe BOSS", WWN: "eui.222"},
	}

	// Non-rotational >= 500 GB -> picks 960 GB NVMe (not 480 GB BOSS and not 2 TB HDD)
	d, err := ramdisk.SelectRootDevice(disks, map[string]any{
		"rotational": false,
		"size":       ">= 500",
	})
	if err != nil || d.Name != "/dev/nvme0n1" {
		t.Fatalf("got (%+v, %v), want /dev/nvme0n1", d, err)
	}

	// <or> operator matching WWN
	d2, err := ramdisk.SelectRootDevice(disks, map[string]any{
		"wwn": "<or> eui.999 eui.222",
	})
	if err != nil || d2.Name != "/dev/nvme1n1" {
		t.Fatalf("got (%+v, %v), want /dev/nvme1n1", d2, err)
	}
}

func TestDiskEraseAndStreamingGzipImageWrite(t *testing.T) {
	// Create a 3 MiB fake block device filled with non-zero bytes
	devPath := filepath.Join(t.TempDir(), "fake-nvme0n1")
	initial := bytes.Repeat([]byte{0xAA}, 3<<20)
	if err := os.WriteFile(devPath, initial, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Metadata wipe zeroes first 1 MiB and last 1 MiB
	ops := ramdisk.NewDiskOps(nil)
	ops.DryRunCmds = true
	if err := ops.EraseDeviceMetadata(devPath); err != nil {
		t.Fatalf("EraseDeviceMetadata: %v", err)
	}
	afterWipe, _ := os.ReadFile(devPath)
	if !bytes.Equal(afterWipe[:1024], make([]byte, 1024)) || !bytes.Equal(afterWipe[len(afterWipe)-1024:], make([]byte, 1024)) {
		t.Fatalf("expected head and tail metadata zeroed")
	}

	// 2. Stream a gzip-compressed raw OS image with SHA256 verification
	rawImage := []byte("EFI-PARTITION-AND-UBUNTU-ROOTFS-IMAGE-BYTES")
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write(rawImage)
	_ = gw.Close()
	gzBytes := gzBuf.Bytes()
	sum := sha256.Sum256(gzBytes)
	sumHex := hex.EncodeToString(sum[:])

	ops.HTTPClient = &http.Client{Transport: bytesRT{body: gzBytes}}
	written, err := ops.StreamImageToDevice(context.Background(), "https://images.local/ubuntu.raw.gz", sumHex, "sha256", devPath)
	if err != nil {
		t.Fatalf("StreamImageToDevice: %v", err)
	}
	if written != int64(len(rawImage)) {
		t.Fatalf("written = %d, want %d", written, len(rawImage))
	}
	onDisk, _ := os.ReadFile(devPath)
	if !bytes.Equal(onDisk[:len(rawImage)], rawImage) {
		t.Fatalf("disk contents mismatch: got %q, want %q", string(onDisk[:len(rawImage)]), string(rawImage))
	}

	// 3. Corrupt checksum is rejected
	if _, err := ops.StreamImageToDevice(context.Background(), "https://images.local/ubuntu.raw.gz", "0000000000000000000000000000000000000000000000000000000000000000", "sha256", devPath); err == nil {
		t.Fatalf("expected checksum mismatch error")
	}
}
