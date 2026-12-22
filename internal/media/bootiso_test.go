package media_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oliver-frommel/marto/internal/media"
)

func buildSyntheticBaseBootISO(t *testing.T) string {
	t.Helper()
	var grub strings.Builder
	grub.WriteString("set timeout=1\n")
	grub.WriteString(media.CmdlineSentinelBegin)
	baseLine := `set marto_extra_args=""`
	grub.WriteString(baseLine)
	grub.WriteString(strings.Repeat(" ", 4096-len(baseLine)))
	grub.WriteString(media.CmdlineSentinelEnd)
	grub.WriteString("\nmenuentry \"marto-agent\" {\n  linux /boot/vmlinuz $marto_extra_args\n}\n")

	cfgHdr := `{"marto_config_magic":"MARTO_BOOT_CONFIG_V1","slot_bytes":65536}`
	cfgBuf := cfgHdr + strings.Repeat(" ", 65535-len(cfgHdr)) + "\n"

	isoBytes, err := media.BuildISO9660("MARTO-AGENT", []media.ISOFile{
		{Path: "boot/grub/grub.cfg", Content: []byte(grub.String())},
		{Path: "marto/config.json", Content: []byte(cfgBuf)},
	})
	if err != nil {
		t.Fatalf("BuildISO9660: %v", err)
	}
	p := filepath.Join(t.TempDir(), "marto-agent.iso")
	if err := os.WriteFile(p, isoBytes, 0o644); err != nil {
		t.Fatalf("write base iso: %v", err)
	}
	return p
}

func TestBootISOInspectPatchAndHTTPServing(t *testing.T) {
	basePath := buildSyntheticBaseBootISO(t)
	origBytes, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatal(err)
	}

	mgr, err := media.NewManager(media.Config{
		RootDir: t.TempDir(),
		BaseURL: "http://marto.local:6385/media",
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	netData := []byte(`{"links":[{"id":"eth0","type":"phy","ethernet_mac_address":"52:54:00:aa:bb:cc"}],"networks":[{"id":"n0","type":"ipv6","link":"eth0","ip_address":"fd00:b0b::50","netmask":"64"}]}`)
	servedURL, err := mgr.BuildBootISO(context.Background(), media.BootISOOptions{
		BaseISOURL:  basePath,
		NodeUUID:    "node-uuid-1234",
		APIURL:      "http://[fd00:b0b::10:1]:6385",
		KernelArgs:  []string{"ipa-api-url=http://[fd00:b0b::10:1]:6385", "ipa-inspection-collectors=default"},
		CACertPEM:   []byte("-----BEGIN CERTIFICATE-----\nFAKE\n-----END CERTIFICATE-----\n"),
		NetworkData: netData,
	})
	if err != nil {
		t.Fatalf("BuildBootISO: %v", err)
	}
	if servedURL != "http://marto.local:6385/media/nodes/node-uuid-1234/boot.iso" {
		t.Fatalf("unexpected served URL: %s", servedURL)
	}

	// Verify base ISO was NOT mutated on disk.
	afterBase, _ := os.ReadFile(basePath)
	if !bytes.Equal(origBytes, afterBase) {
		t.Fatalf("base ISO file was unexpectedly modified")
	}

	// Fetch full overlaid boot.iso via HTTP handler.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/nodes/node-uuid-1234/boot.iso", nil)
	mgr.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET boot.iso = %d", rec.Code)
	}
	got := rec.Body.Bytes()
	if len(got) != len(origBytes) {
		t.Fatalf("overlaid ISO size = %d, want exact base size %d", len(got), len(origBytes))
	}

	// Verify patched GRUB cmdline line inside overlaid bytes.
	wantCmdline := `set marto_extra_args="ipa-api-url=http://[fd00:b0b::10:1]:6385 ipa-inspection-collectors=default marto-node-uuid=node-uuid-1234"`
	if !bytes.Contains(got, []byte(wantCmdline)) {
		t.Fatalf("overlaid ISO missing patched GRUB cmdline %q", wantCmdline)
	}

	// Verify patched /marto/config.json is valid JSON with all fields intact.
	slots, err := media.InspectBootISO(basePath)
	if err != nil {
		t.Fatalf("InspectBootISO: %v", err)
	}
	cfgSlice := got[slots.ConfigOffset : slots.ConfigOffset+int64(slots.ConfigLength)]
	var parsed media.BootNodeConfig
	if err := json.Unmarshal(cfgSlice, &parsed); err != nil {
		t.Fatalf("patched config.json is not valid JSON: %v", err)
	}
	if parsed.NodeUUID != "node-uuid-1234" || parsed.APIURL != "http://[fd00:b0b::10:1]:6385" || len(parsed.NetworkData) == 0 {
		t.Fatalf("unexpected parsed BootNodeConfig: %+v", parsed)
	}

	// Verify HTTP Range request crossing right into the cmdline patch slot (Dell iDRAC / qemu-bmc random access).
	rangeStart := slots.CmdlineOffset - 16
	rangeEnd := slots.CmdlineOffset + 120
	rangeReq := httptest.NewRequest(http.MethodGet, "/nodes/node-uuid-1234/boot.iso", nil)
	rangeReq.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", rangeStart, rangeEnd))
	rangeRec := httptest.NewRecorder()
	mgr.Handler().ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content, got %d", rangeRec.Code)
	}
	part, _ := io.ReadAll(rangeRec.Body)
	if !bytes.Equal(part, got[rangeStart:rangeEnd+1]) {
		t.Fatalf("HTTP Range slice did not match overlaid ISO bytes")
	}
}

func TestBuildBootISOUpstreamIPAPassthrough(t *testing.T) {
	// Stock upstream IPA ISO without marto patch slots should pass through untouched.
	plainISO, err := media.BuildISO9660("IPA-UPSTREAM", []media.ISOFile{
		{Path: "vmlinuz", Content: []byte("fake-kernel")},
	})
	if err != nil {
		t.Fatal(err)
	}
	plainPath := filepath.Join(t.TempDir(), "upstream-ipa.iso")
	if err := os.WriteFile(plainPath, plainISO, 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := media.NewManager(media.Config{
		RootDir: t.TempDir(),
		BaseURL: "http://marto.local:6385/media",
	})
	if err != nil {
		t.Fatal(err)
	}
	gotURL, err := mgr.BuildBootISO(context.Background(), media.BootISOOptions{
		BaseISOURL: plainPath,
		NodeUUID:   "node-upstream",
		APIURL:     "http://marto.local:6385",
	})
	if err != nil {
		t.Fatalf("BuildBootISO passthrough: %v", err)
	}
	if gotURL != plainPath {
		t.Fatalf("expected passthrough URL %q, got %q", plainPath, gotURL)
	}
}

// TestRealBootISOPatch verifies a real grub-mkrescue built marto-agent.iso when
// MARTO_TEST_BOOT_ISO is set (run automatically in the ramdisk-iso CI job).
func TestRealBootISOPatch(t *testing.T) {
	isoPath := os.Getenv("MARTO_TEST_BOOT_ISO")
	if isoPath == "" {
		t.Skip("MARTO_TEST_BOOT_ISO not set")
	}
	slots, err := media.InspectBootISO(isoPath)
	if err != nil {
		t.Fatalf("InspectBootISO(%s): %v", isoPath, err)
	}
	if slots.CmdlineOffset < 0 || slots.CmdlineLength != 4096 {
		t.Fatalf("expected 4096-byte cmdline slot, got offset=%d len=%d", slots.CmdlineOffset, slots.CmdlineLength)
	}
	if slots.ConfigOffset < 0 || slots.ConfigLength != 65536 {
		t.Fatalf("expected 65536-byte config slot, got offset=%d len=%d", slots.ConfigOffset, slots.ConfigLength)
	}

	mgr, err := media.NewManager(media.Config{
		RootDir: t.TempDir(),
		BaseURL: "http://marto.local:6385/media",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.BuildBootISO(context.Background(), media.BootISOOptions{
		BaseISOURL: isoPath,
		NodeUUID:   "ci-real-iso-node",
		APIURL:     "http://[fd00:b0b::10:1]:6385",
		KernelArgs: []string{"ipa-api-url=http://[fd00:b0b::10:1]:6385"},
	}); err != nil {
		t.Fatalf("BuildBootISO on real ISO: %v", err)
	}

	// Range-read the patched config slot directly via HTTP handler.
	req := httptest.NewRequest(http.MethodGet, "/nodes/ci-real-iso-node/boot.iso", nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", slots.ConfigOffset, slots.ConfigOffset+int64(slots.ConfigLength)-1))
	rec := httptest.NewRecorder()
	mgr.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d", rec.Code)
	}
	var cfg media.BootNodeConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatalf("unmarshal patched config.json from real ISO: %v", err)
	}
	if cfg.NodeUUID != "ci-real-iso-node" || cfg.APIURL != "http://[fd00:b0b::10:1]:6385" {
		t.Fatalf("unexpected patched real ISO config: %+v", cfg)
	}
}
