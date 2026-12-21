package media

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5" //nolint:gosec // Ironic supports MD5 checksums for legacy image compatibility
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sarcastic-metal/sarcastic/internal/store"
)

// Manager implements Service: streaming HTTP image cache, pure-Go ISO9660
// configdrive builder, and embedded HTTP(S) virtual media file server.
// When BlobStore is configured, per-node ISOs (configdrive.iso, boot.iso) are
// stored in SQLite/PostgreSQL so any stateless replica can serve them with HTTP Range support.
type Manager struct {
	rootDir    string
	baseURL    string
	httpClient *http.Client
	blobStore  store.MediaBlobStore

	mu       sync.Mutex
	inFlight map[string]*sync.Mutex
}

// Config configures the Media Manager.
type Config struct {
	RootDir    string               // Local directory for cached large OS/IPA images
	BaseURL    string               // Externally reachable URL prefix BMCs mount from (e.g. https://10.0.0.5:6385/media)
	HTTPClient *http.Client         // Optional custom HTTP client for downloading upstream images
	BlobStore  store.MediaBlobStore // Optional DB blob store for stateless multi-replica node ISOs
}

func NewManager(cfg Config) (*Manager, error) {
	if cfg.RootDir == "" {
		cfg.RootDir = filepath.Join(os.TempDir(), "sarcastic-media")
	}
	for _, sub := range []string{"images", "nodes"} {
		if err := os.MkdirAll(filepath.Join(cfg.RootDir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("create media dir: %w", err)
		}
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Minute}
	}
	return &Manager{
		rootDir:    cfg.RootDir,
		baseURL:    strings.TrimRight(cfg.BaseURL, "/"),
		httpClient: client,
		blobStore:  cfg.BlobStore,
		inFlight:   make(map[string]*sync.Mutex),
	}, nil
}

// Handler returns an http.Handler serving cached images and per-node ISOs.
// Per-node ISOs (/nodes/{uuid}/{file}) are served directly from BlobStore when
// configured (with HTTP Range support via http.ServeContent for Dell iDRAC virtual media),
// falling back to local disk otherwise.
func (m *Manager) Handler() http.Handler {
	fs := http.FileServer(http.Dir(m.rootDir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := strings.TrimPrefix(r.URL.Path, "/")
		if m.blobStore != nil && strings.HasPrefix(clean, "nodes/") {
			parts := strings.Split(strings.TrimPrefix(clean, "nodes/"), "/")
			if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
				data, err := m.blobStore.GetNodeMedia(r.Context(), parts[0], parts[1])
				if err == nil {
					w.Header().Set("Content-Type", "application/octet-stream")
					http.ServeContent(w, r, parts[1], time.Time{}, bytes.NewReader(data))
					return
				}
			}
		}
		fs.ServeHTTP(w, r)
	})
}

func (m *Manager) lockKey(key string) func() {
	m.mu.Lock()
	l, ok := m.inFlight[key]
	if !ok {
		l = &sync.Mutex{}
		m.inFlight[key] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// EnsureCachedImage downloads sourceURL into the local disk cache, verifies its
// checksum if provided, and returns the URL served to the BMC.
func (m *Manager) EnsureCachedImage(ctx context.Context, sourceURL, checksum, checksumAlgo string) (string, error) {
	if sourceURL == "" {
		return "", fmt.Errorf("image source URL is empty")
	}

	keyHash := sha256.Sum256([]byte(sourceURL + "|" + checksum))
	key := hex.EncodeToString(keyHash[:16])
	ext := filepath.Ext(strings.Split(sourceURL, "?")[0])
	if ext == "" || len(ext) > 8 {
		ext = ".img"
	}
	fileName := key + ext
	destPath := filepath.Join(m.rootDir, "images", fileName)

	unlock := m.lockKey(fileName)
	defer unlock()

	if _, err := os.Stat(destPath); err == nil {
		return m.baseURL + "/images/" + fileName, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download image %s: %w", sourceURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("download image %s: HTTP %d", sourceURL, resp.StatusCode)
	}

	tmpPath := destPath + ".tmp"
	f, err := os.Create(tmpPath)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}()

	var w io.Writer = f
	var hasher hash.Hash
	if checksum != "" {
		hasher, err = newChecksumHasher(checksum, checksumAlgo)
		if err != nil {
			return "", err
		}
		w = io.MultiWriter(f, hasher)
	}

	if _, err := io.Copy(w, resp.Body); err != nil {
		return "", fmt.Errorf("stream image %s: %w", sourceURL, err)
	}
	if err := f.Close(); err != nil {
		return "", err
	}

	if hasher != nil {
		got := hex.EncodeToString(hasher.Sum(nil))
		want := strings.ToLower(strings.TrimSpace(checksum))
		if got != want {
			return "", fmt.Errorf("checksum mismatch for %s: got %s, want %s", sourceURL, got, want)
		}
	}

	if err := os.Rename(tmpPath, destPath); err != nil {
		return "", err
	}
	return m.baseURL + "/images/" + fileName, nil
}

// BuildConfigDriveISO writes a cloud-init config-2 ISO9660 image for nodeUUID
// (to BlobStore when configured for multi-replica HA, otherwise local disk)
// and returns its served URL.
func (m *Manager) BuildConfigDriveISO(ctx context.Context, nodeUUID string, input ConfigDriveInput) (string, error) {
	var isoBytes []byte
	if len(input.RawISO) > 0 {
		isoBytes = input.RawISO
	} else {
		files := make([]ISOFile, 0, 3)
		if len(input.MetaData) > 0 {
			files = append(files, ISOFile{Path: "openstack/latest/meta_data.json", Content: input.MetaData})
		} else {
			files = append(files, ISOFile{Path: "openstack/latest/meta_data.json", Content: []byte(`{"uuid":"` + nodeUUID + `"}`)})
		}
		if len(input.UserData) > 0 {
			files = append(files, ISOFile{Path: "openstack/latest/user_data", Content: input.UserData})
		}
		if len(input.NetworkData) > 0 {
			files = append(files, ISOFile{Path: "openstack/latest/network_data.json", Content: input.NetworkData})
		}
		var err error
		isoBytes, err = BuildISO9660("config-2", files)
		if err != nil {
			return "", err
		}
	}

	if m.blobStore != nil {
		if err := m.blobStore.SaveNodeMedia(ctx, nodeUUID, "configdrive.iso", isoBytes); err != nil {
			return "", err
		}
		return m.baseURL + "/nodes/" + nodeUUID + "/configdrive.iso", nil
	}

	nodeDir := filepath.Join(m.rootDir, "nodes", nodeUUID)
	if err := os.MkdirAll(nodeDir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "configdrive.iso"), isoBytes, 0o644); err != nil {
		return "", err
	}
	return m.baseURL + "/nodes/" + nodeUUID + "/configdrive.iso", nil
}

// ParseConfigDrive normalizes BMO's configdrive payload (either a base64-encoded
// gzipped ISO9660 string or a JSON object with meta_data/user_data/network_data).
func ParseConfigDrive(raw any) (ConfigDriveInput, error) {
	switch v := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return ConfigDriveInput{}, nil
		}
		decoded, err := base64.StdEncoding.DecodeString(trimmed)
		if err != nil {
			return ConfigDriveInput{}, fmt.Errorf("decode base64 configdrive: %w", err)
		}
		// Automatically gunzip if gzip magic bytes (0x1f 0x8b) are present.
		if len(decoded) >= 2 && decoded[0] == 0x1f && decoded[1] == 0x8b {
			gr, err := gzip.NewReader(bytes.NewReader(decoded))
			if err != nil {
				return ConfigDriveInput{}, fmt.Errorf("gunzip configdrive: %w", err)
			}
			defer gr.Close()
			unpacked, err := io.ReadAll(io.LimitReader(gr, 64<<20))
			if err != nil {
				return ConfigDriveInput{}, fmt.Errorf("read gunzipped configdrive: %w", err)
			}
			decoded = unpacked
		}
		return ConfigDriveInput{RawISO: decoded}, nil

	case map[string]any:
		var out ConfigDriveInput
		if md, ok := v["meta_data"]; ok && md != nil {
			b, err := json.Marshal(md)
			if err != nil {
				return ConfigDriveInput{}, err
			}
			out.MetaData = b
		}
		if ud, ok := v["user_data"]; ok && ud != nil {
			switch s := ud.(type) {
			case string:
				out.UserData = []byte(s)
			default:
				b, _ := json.Marshal(s)
				out.UserData = b
			}
		}
		if nd, ok := v["network_data"]; ok && nd != nil {
			b, err := json.Marshal(nd)
			if err != nil {
				return ConfigDriveInput{}, err
			}
			out.NetworkData = b
		}
		return out, nil
	default:
		return ConfigDriveInput{}, fmt.Errorf("unsupported configdrive type %T", raw)
	}
}

// BuildBootISO prepares per-node IPA boot media with embedded cmdline, TLS CA,
// and optional static network_data.json (for zero-DHCP virtual media boot).
func (m *Manager) BuildBootISO(ctx context.Context, opts BootISOOptions) (string, error) {
	files := []ISOFile{
		{Path: "ipa/cmdline", Content: []byte(strings.Join(opts.KernelArgs, " "))},
	}
	if len(opts.CACertPEM) > 0 {
		files = append(files, ISOFile{Path: "ipa/ca.pem", Content: opts.CACertPEM})
	}
	if len(opts.NetworkData) > 0 {
		files = append(files, ISOFile{Path: "openstack/latest/network_data.json", Content: opts.NetworkData})
	}
	isoBytes, err := BuildISO9660("IPA-BOOT", files)
	if err != nil {
		return "", err
	}
	if m.blobStore != nil {
		if err := m.blobStore.SaveNodeMedia(ctx, opts.NodeUUID, "boot.iso", isoBytes); err != nil {
			return "", err
		}
		return m.baseURL + "/nodes/" + opts.NodeUUID + "/boot.iso", nil
	}
	nodeDir := filepath.Join(m.rootDir, "nodes", opts.NodeUUID)
	if err := os.MkdirAll(nodeDir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "boot.iso"), isoBytes, 0o644); err != nil {
		return "", err
	}
	return m.baseURL + "/nodes/" + opts.NodeUUID + "/boot.iso", nil
}

// CleanupNodeMedia removes temporary configdrive and boot ISOs from BlobStore and disk.
func (m *Manager) CleanupNodeMedia(ctx context.Context, nodeUUID string) error {
	if m.blobStore != nil {
		_ = m.blobStore.DeleteNodeMedia(ctx, nodeUUID)
	}
	return os.RemoveAll(filepath.Join(m.rootDir, "nodes", nodeUUID))
}

func newChecksumHasher(checksum, algo string) (hash.Hash, error) {
	a := strings.ToLower(strings.TrimSpace(algo))
	if a == "" {
		switch len(strings.TrimSpace(checksum)) {
		case 32:
			a = "md5"
		case 64:
			a = "sha256"
		case 128:
			a = "sha512"
		default:
			a = "sha256"
		}
	}
	switch a {
	case "md5":
		return md5.New(), nil //nolint:gosec
	case "sha256":
		return sha256.New(), nil
	case "sha512":
		return sha512.New(), nil
	default:
		return nil, fmt.Errorf("unsupported checksum algorithm %q", algo)
	}
}
