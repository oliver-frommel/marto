package e2e_test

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
	"strings"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/nodes"
	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/ports"
	"github.com/riverqueue/river"

	"github.com/oliver-frommel/marto/internal/agent/ipa"
	"github.com/oliver-frommel/marto/internal/api/ironic"
	"github.com/oliver-frommel/marto/internal/bmc/redfish"
	"github.com/oliver-frommel/marto/internal/engine"
	"github.com/oliver-frommel/marto/internal/idracsim"
	"github.com/oliver-frommel/marto/internal/media"
	"github.com/oliver-frommel/marto/internal/ramdisk"
	"github.com/oliver-frommel/marto/internal/store/sqlite"
	"github.com/oliver-frommel/marto/internal/telemetry"
	"github.com/oliver-frommel/marto/internal/workflow"
)

// TestZeroPythonFullStackWithNativeMartoAgent proves 100% pure-Go end-to-end
// bare-metal provisioning: Gophercloud v2 -> marto control plane (SQLite WAL +
// River + Redfish + DB-backed Media) <-> REAL marto-agent (ramdisk.Agent)
// writing a real gzipped OS image & config-2 ISO onto a real file-backed block device!
func TestZeroPythonFullStackWithNativeMartoAgent(t *testing.T) {
	ctx := context.Background()

	// Prepare synthetic Linux sysfs + real 4 MiB target block device file for marto-agent
	sysRoot := t.TempDir()
	mkFile := func(rel, content string) {
		p := filepath.Join(sysRoot, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(content), 0o644)
	}
	mkFile("proc/cpuinfo", "processor : 0\nmodel name : Intel Xeon Gold 6430\n")
	mkFile("proc/meminfo", "MemTotal: 134217728 kB\n")
	mkFile("sys/class/dmi/id/sys_vendor", "Dell Inc.\n")
	mkFile("sys/class/dmi/id/product_name", "PowerEdge R650\n")
	mkFile("sys/class/net/eno1/address", "aa:bb:cc:dd:ee:77\n")
	mkFile("sys/class/net/eno1/carrier", "1\n")
	_ = os.MkdirAll(filepath.Join(sysRoot, "sys/firmware/efi"), 0o755)

	fakeDiskPath := filepath.Join(t.TempDir(), "nvme0n1.img")
	if err := os.WriteFile(fakeDiskPath, bytes.Repeat([]byte{0xFF}, 4<<20), 0o600); err != nil {
		t.Fatal(err)
	}

	// Prepare a gzipped raw OS image + SHA256 checksum
	rawOS := []byte("REAL-PURE-GO-PROVISIONED-LINUX-DISK-IMAGE-HEADER-0123456789")
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write(rawOS)
	_ = gw.Close()
	gzOS := gzBuf.Bytes()
	osSum := sha256.Sum256(gzOS)
	osSumHex := hex.EncodeToString(osSum[:])

	// Boot real marto control plane (SQLite + River + Redfish + DB-backed Media)
	st, err := sqlite.Open(filepath.Join(t.TempDir(), "marto-native-agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	simBMC := idracsim.New(idracsim.Faults{})
	rfDriver := redfish.New(redfish.WithTransport(handlerRT{h: simBMC}), redfish.WithVerifyPolicy(2, time.Millisecond))
	mediaMgr, err := media.NewManager(media.Config{
		RootDir:    t.TempDir(),
		BaseURL:    "http://marto.local/media",
		HTTPClient: &http.Client{Transport: staticUpstreamImageRT{data: gzOS}},
		BlobStore:  st,
	})
	if err != nil {
		t.Fatal(err)
	}

	metrics := telemetry.NewMetrics()
	eng := engine.New(st, rfDriver, metrics, nil)
	eng.SetMediaService(mediaMgr)

	srv := ironic.NewServer(st, eng, ironic.Config{
		MediaHandler: mediaMgr.Handler(),
		Metrics:      metrics,
	})

	// Wire real marto-agent talking to marto control plane AND serving /v1/commands to marto!
	nativeAgent := ramdisk.NewAgent(ramdisk.Config{
		APIURL:         "http://marto.local",
		CallbackURL:    "http://agent.local:9999",
		SysRoot:        sysRoot,
		DeviceOverride: fakeDiskPath,
		DryRunCmds:     true,
		HTTPClient:     &http.Client{Transport: handlerRT{h: srv}},
	})
	eng.SetAgentClient(
		ipa.NewClient(ipa.WithTransport(handlerRT{h: nativeAgent.Handler()}), ipa.WithPollInterval(5*time.Millisecond)),
		engine.AgentConfig{
			APIURL:           "http://marto.local",
			DefaultIPAISO:    "http://images.local/marto-agent.iso",
			FastTrack:        true,
			HeartbeatTimeout: 60 * time.Second,
		},
	)

	disp, err := workflow.NewRiverDispatcher(st, eng, workflow.RiverConfig{
		MaxWorkers:        2,
		FetchPollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := disp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = disp.Stop(stopCtx)
	}()
	eng.SetDispatcher(disp)

	jobDone, cancelSub := disp.Client().Subscribe(river.EventKindJobCompleted)
	defer cancelSub()

	client := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{
			HTTPClient: http.Client{Transport: handlerRT{h: srv}},
		},
		Endpoint: "http://marto.local/v1/",
		Type:     "baremetal",
	}
	client.Microversion = "1.89"

	// 1. Register host + boot MAC via Gophercloud
	created, err := nodes.Create(ctx, client, nodes.CreateOpts{
		Name:   "zero-python-dell-01",
		Driver: "idrac-redfish",
		DriverInfo: map[string]any{
			"redfish_address": "idrac-redfish://10.30.0.10/redfish/v1/Systems/System.Embedded.1",
		},
	}).Extract()
	if err != nil {
		t.Fatalf("nodes.Create: %v", err)
	}
	if _, err := ports.Create(ctx, client, ports.CreateOpts{
		NodeUUID: created.UUID,
		Address:  "aa:bb:cc:dd:ee:77",
	}).Extract(); err != nil {
		t.Fatalf("ports.Create: %v", err)
	}

	// 2. manage -> inspect (real marto-agent inspects sysfs and posts /v1/continue_inspection!)
	for _, verb := range []nodes.TargetProvisionState{nodes.TargetManage, nodes.TargetInspect} {
		if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{Target: verb}).ExtractErr(); err != nil {
			t.Fatalf("ChangeProvisionState(%s): %v", verb, err)
		}
		waitRiverJob(t, jobDone)
	}
	if uuid, err := nativeAgent.Inspect(ctx); err != nil || uuid != created.UUID {
		t.Fatalf("nativeAgent.Inspect: uuid=%q err=%v", uuid, err)
	}

	// 3. provide (real marto-agent wipes disk head & tail metadata!)
	if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{Target: nodes.TargetProvide}).ExtractErr(); err != nil {
		t.Fatalf("provide: %v", err)
	}
	waitRiverJob(t, jobDone)

	if err := nativeAgent.Lookup(ctx); err != nil {
		t.Fatalf("nativeAgent.Lookup: %v", err)
	}
	if err := nativeAgent.Heartbeat(ctx); err != nil {
		t.Fatalf("nativeAgent.Heartbeat(clean): %v", err)
	}
	waitRiverJob(t, jobDone)

	// Confirm disk was actually wiped (leading 0xFF replaced by 0x00)
	wiped, _ := os.ReadFile(fakeDiskPath)
	if wiped[0] != 0x00 {
		t.Fatalf("expected disk head wiped to 0x00, got 0x%x", wiped[0])
	}

	// 4. Deploy gzipped OS image + configdrive via real marto-agent!
	if _, err := nodes.Update(ctx, client, created.UUID, nodes.UpdateOpts{
		nodes.UpdateOperation{Op: nodes.AddOp, Path: "/instance_info/image_source", Value: "https://images.local/ubuntu.raw.gz"},
		nodes.UpdateOperation{Op: nodes.AddOp, Path: "/instance_info/image_os_hash_algo", Value: "sha256"},
		nodes.UpdateOperation{Op: nodes.AddOp, Path: "/instance_info/image_os_hash_value", Value: osSumHex},
	}).Extract(); err != nil {
		t.Fatalf("nodes.Update: %v", err)
	}
	if err := nodes.ChangeProvisionState(ctx, client, created.UUID, nodes.ProvisionStateOpts{
		Target:      nodes.TargetActive,
		ConfigDrive: map[string]any{"user_data": "#cloud-config\nhostname: zero-python-dell-01\n"},
	}).ExtractErr(); err != nil {
		t.Fatalf("deploy active: %v", err)
	}
	waitRiverJob(t, jobDone)

	if err := nativeAgent.Heartbeat(ctx); err != nil {
		t.Fatalf("nativeAgent.Heartbeat(deploy): %v", err)
	}
	waitRiverJob(t, jobDone)

	// Verify node is active AND the real disk file has BOTH the decompressed OS image AND the config-2 ISO!
	active, err := nodes.Get(ctx, client, created.UUID).Extract()
	if err != nil || active.ProvisionState != "active" {
		t.Fatalf("expected active, got %+v err=%v", active, err)
	}
	diskData, _ := os.ReadFile(fakeDiskPath)
	if !bytes.Equal(diskData[:len(rawOS)], rawOS) {
		t.Fatalf("decompressed OS image not written to disk: got %q", string(diskData[:len(rawOS)]))
	}
	if !strings.Contains(string(diskData), "hostname: zero-python-dell-01") || !bytes.Contains(diskData, []byte("CD001")) {
		t.Fatalf("config-2 ISO9660 configdrive not found on target disk")
	}
	// Verify unused reader import not needed
	_ = io.Discard
}
