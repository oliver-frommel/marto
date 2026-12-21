package media_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sarcastic-metal/sarcastic/internal/media"
	"github.com/sarcastic-metal/sarcastic/internal/store/memory"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBuildISO9660ConfigDrive(t *testing.T) {
	isoBytes, err := media.BuildISO9660("config-2", []media.ISOFile{
		{Path: "openstack/latest/meta_data.json", Content: []byte(`{"uuid":"node-1"}`)},
		{Path: "openstack/latest/user_data", Content: []byte("#cloud-config\nhostname: worker-0\n")},
		{Path: "openstack/latest/network_data.json", Content: []byte(`{"links":[]}`)},
	})
	if err != nil {
		t.Fatalf("BuildISO9660: %v", err)
	}

	// Verify ECMA-119 Primary Volume Descriptor at sector 16 (offset 32768)
	pvd := isoBytes[16*2048 : 17*2048]
	if pvd[0] != 0x01 || string(pvd[1:6]) != "CD001" {
		t.Fatalf("invalid PVD signature: type=%x id=%q", pvd[0], string(pvd[1:6]))
	}
	if volID := strings.TrimSpace(string(pvd[40:72])); volID != "config-2" {
		t.Fatalf("volume ID = %q, want config-2", volID)
	}
	// Verify Volume Descriptor Set Terminator at sector 17
	term := isoBytes[17*2048 : 18*2048]
	if term[0] != 0xFF || string(term[1:6]) != "CD001" {
		t.Fatalf("invalid terminator descriptor")
	}
	// Verify embedded payloads exist intact in the ISO image
	if !bytes.Contains(isoBytes, []byte("#cloud-config\nhostname: worker-0\n")) {
		t.Fatalf("user_data payload not found in ISO")
	}
	if !bytes.Contains(isoBytes, []byte(`{"uuid":"node-1"}`)) {
		t.Fatalf("meta_data.json payload not found in ISO")
	}
}

func TestParseConfigDriveBase64GzipAndJSON(t *testing.T) {
	// 1. Gzipped + Base64 raw ISO (BMO default format)
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, _ = gw.Write([]byte("RAW-ISO-BYTES"))
	_ = gw.Close()
	encoded := base64.StdEncoding.EncodeToString(gz.Bytes())

	parsed, err := media.ParseConfigDrive(encoded)
	if err != nil {
		t.Fatalf("ParseConfigDrive(base64+gzip): %v", err)
	}
	if string(parsed.RawISO) != "RAW-ISO-BYTES" {
		t.Fatalf("got %q, want RAW-ISO-BYTES", string(parsed.RawISO))
	}

	// 2. JSON dict format
	parsed2, err := media.ParseConfigDrive(map[string]any{
		"meta_data":    map[string]any{"uuid": "abc"},
		"user_data":    "#cloud-config",
		"network_data": map[string]any{"networks": []any{}},
	})
	if err != nil {
		t.Fatalf("ParseConfigDrive(map): %v", err)
	}
	if string(parsed2.UserData) != "#cloud-config" || !strings.Contains(string(parsed2.MetaData), `"abc"`) {
		t.Fatalf("unexpected parsed map configdrive: %+v", parsed2)
	}
}

func TestImageCacheAndServing(t *testing.T) {
	imgBody := []byte("FAKE-LIVE-ISO-PAYLOAD-1234567890")
	sum := sha256.Sum256(imgBody)
	sumHex := hex.EncodeToString(sum[:])

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(imgBody)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	mgr, err := media.NewManager(media.Config{
		RootDir:    t.TempDir(),
		BaseURL:    "https://sarcastic.local/media",
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Valid checksum succeeds and serves over Handler()
	servedURL, err := mgr.EnsureCachedImage(context.Background(), "https://upstream.local/live.iso", sumHex, "sha256")
	if err != nil {
		t.Fatalf("EnsureCachedImage: %v", err)
	}
	relPath := strings.TrimPrefix(servedURL, "https://sarcastic.local/media")
	req := httptest.NewRequest(http.MethodGet, relPath, nil)
	rec := httptest.NewRecorder()
	mgr.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), imgBody) {
		t.Fatalf("served image mismatch: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// Bad checksum fails
	if _, err := mgr.EnsureCachedImage(context.Background(), "https://upstream.local/corrupt.iso", strings.Repeat("0", 64), "sha256"); err == nil {
		t.Fatalf("expected checksum mismatch error")
	}

	// Build & cleanup configdrive
	cdURL, err := mgr.BuildConfigDriveISO(context.Background(), "node-123", media.ConfigDriveInput{
		UserData: []byte("#cloud-config\n"),
	})
	if err != nil || !strings.HasSuffix(cdURL, "/nodes/node-123/configdrive.iso") {
		t.Fatalf("BuildConfigDriveISO: url=%q err=%v", cdURL, err)
	}
	if err := mgr.CleanupNodeMedia(context.Background(), "node-123"); err != nil {
		t.Fatalf("CleanupNodeMedia: %v", err)
	}
}

func TestStatelessDBBackedMediaAndRangeRequests(t *testing.T) {
	ctx := context.Background()
	sharedDB := memory.New()

	// Replica A builds configdrive.iso into the shared DB (not on Replica B's disk!)
	replicaA, err := media.NewManager(media.Config{
		RootDir:   t.TempDir(),
		BaseURL:   "https://sarcastic.local/media",
		BlobStore: sharedDB,
	})
	if err != nil {
		t.Fatal(err)
	}
	cdURL, err := replicaA.BuildConfigDriveISO(ctx, "node-ha-1", media.ConfigDriveInput{
		UserData: []byte("#cloud-config\nhostname: ha-node\n"),
	})
	if err != nil {
		t.Fatalf("Replica A BuildConfigDriveISO: %v", err)
	}

	// Replica B has a completely separate empty local directory, yet serves the exact ISO with HTTP Range support!
	replicaB, err := media.NewManager(media.Config{
		RootDir:   t.TempDir(),
		BaseURL:   "https://sarcastic.local/media",
		BlobStore: sharedDB,
	})
	if err != nil {
		t.Fatal(err)
	}
	relPath := strings.TrimPrefix(cdURL, "https://sarcastic.local/media")
	req := httptest.NewRequest(http.MethodGet, relPath, nil)
	req.Header.Set("Range", "bytes=32768-32773") // PVD magic at sector 16 (\x01CD001)
	rec := httptest.NewRecorder()
	replicaB.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content for Dell iDRAC Range read, got %d", rec.Code)
	}
	if got := rec.Body.Bytes(); len(got) != 6 || got[0] != 0x01 || string(got[1:6]) != "CD001" {
		t.Fatalf("unexpected Range payload: %x (%q)", got, string(got))
	}
}
