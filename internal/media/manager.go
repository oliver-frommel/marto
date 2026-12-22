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
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oliver-frommel/marto/internal/store"
)

type refLock struct {
	mu   sync.Mutex
	refs int
}

// Manager implements Service: streaming HTTP image cache, pure-Go ISO9660
// configdrive builder, and embedded HTTP(S) virtual media file server.
// When BlobStore is configured, per-node ISOs (configdrive.iso, boot.iso) are
// stored in SQLite/PostgreSQL so any stateless replica can serve them with HTTP Range support.
type Manager struct {
	rootDir       string
	baseURL       string
	httpClient    *http.Client
	blobStore     store.MediaBlobStore
	maxCacheBytes int64

	mu       sync.Mutex
	inFlight map[string]*refLock
	evictMu  sync.Mutex
}

// Config configures the Media Manager.
type Config struct {
	RootDir       string               // Local directory for cached large OS/IPA images
	BaseURL       string               // Externally reachable URL prefix BMCs mount from (e.g. https://10.0.0.5:6385/media)
	HTTPClient    *http.Client         // Optional custom HTTP client for downloading upstream images
	BlobStore     store.MediaBlobStore // Optional DB blob store for stateless multi-replica node ISOs
	MaxCacheBytes int64                // Optional LRU disk quota for cached images (0 = unlimited)
}

func NewManager(cfg Config) (*Manager, error) {
	if cfg.RootDir == "" {
		cfg.RootDir = filepath.Join(os.TempDir(), "marto-media")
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
		rootDir:       cfg.RootDir,
		baseURL:       strings.TrimRight(cfg.BaseURL, "/"),
		httpClient:    client,
		blobStore:     cfg.BlobStore,
		maxCacheBytes: cfg.MaxCacheBytes,
		inFlight:      make(map[string]*refLock),
	}, nil
}

// Handler returns an http.Handler serving cached images and per-node ISOs.
// Per-node ISOs (/nodes/{uuid}/{file}) are served directly from BlobStore when
// configured (with HTTP Range support via http.ServeContent for Dell iDRAC virtual media),
// supporting zero-copy boot.iso overlays over a shared base marto-agent.iso,
// falling back to local disk otherwise.
func (m *Manager) Handler() http.Handler {
	fs := http.FileServer(http.Dir(m.rootDir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := strings.TrimPrefix(r.URL.Path, "/")
		if strings.HasPrefix(clean, "nodes/") {
			parts := strings.Split(strings.TrimPrefix(clean, "nodes/"), "/")
			if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
				nodeUUID, fileName := parts[0], parts[1]
				if fileName == "boot.iso" && m.serveBootOverlay(w, r, nodeUUID) {
					return
				}
				if m.blobStore != nil {
					data, err := m.blobStore.GetNodeMedia(r.Context(), nodeUUID, fileName)
					if err == nil {
						w.Header().Set("Content-Type", "application/octet-stream")
						http.ServeContent(w, r, fileName, time.Time{}, bytes.NewReader(data))
						return
					}
				}
			}
		}
		fs.ServeHTTP(w, r)
	})
}

func (m *Manager) serveBootOverlay(w http.ResponseWriter, r *http.Request, nodeUUID string) bool {
	var raw []byte
	if m.blobStore != nil {
		if data, err := m.blobStore.GetNodeMedia(r.Context(), nodeUUID, "boot-overlay.json"); err == nil {
			raw = data
		}
	}
	if len(raw) == 0 {
		if data, err := os.ReadFile(filepath.Join(m.rootDir, "nodes", nodeUUID, "boot-overlay.json")); err == nil {
			raw = data
		}
	}
	if len(raw) == 0 {
		return false
	}
	var ov BootISOOverlay
	if err := json.Unmarshal(raw, &ov); err != nil || ov.BasePath == "" {
		return false
	}
	f, err := os.Open(ov.BasePath)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "boot.iso", info.ModTime(), NewOverlayReader(f, info.Size(), ov.Patches))
	return true
}

func (m *Manager) lockKey(key string) func() {
	m.mu.Lock()
	l, ok := m.inFlight[key]
	if !ok {
		l = &refLock{}
		m.inFlight[key] = l
	}
	l.refs++
	m.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		m.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(m.inFlight, key)
		}
		m.mu.Unlock()
	}
}

// EnsureCachedImage downloads sourceURL into the local disk cache, verifies its
// checksum if provided, enforces LRU eviction when MaxCacheBytes > 0, and returns
// the URL served to the BMC.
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
		now := time.Now()
		_ = os.Chtimes(destPath, now, now)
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
	// Align mtime with wall-clock time.Now() (same clock domain as cache-hit os.Chtimes,
	// avoiding Linux CLOCK_REALTIME_COARSE vs CLOCK_REALTIME skew in LRU ordering).
	now := time.Now()
	_ = os.Chtimes(destPath, now, now)
	if m.maxCacheBytes > 0 {
		m.evictCache(fileName)
	}
	return m.baseURL + "/images/" + fileName, nil
}

func (m *Manager) evictCache(keepFileName string) {
	m.evictMu.Lock()
	defer m.evictMu.Unlock()

	imgDir := filepath.Join(m.rootDir, "images")
	entries, err := os.ReadDir(imgDir)
	if err != nil {
		return
	}
	type cachedFile struct {
		name    string
		path    string
		size    int64
		modTime time.Time
	}
	var files []cachedFile
	var total int64
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".tmp") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		total += info.Size()
		files = append(files, cachedFile{
			name:    e.Name(),
			path:    filepath.Join(imgDir, e.Name()),
			size:    info.Size(),
			modTime: info.ModTime(),
		})
	}
	if total <= m.maxCacheBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.Before(files[j].modTime)
	})
	for _, f := range files {
		if total <= m.maxCacheBytes {
			break
		}
		if f.name == keepFileName {
			continue
		}
		if err := os.Remove(f.path); err == nil {
			total -= f.size
		}
	}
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

// BuildBootISO prepares per-node ramdisk boot media with embedded cmdline, TLS CA,
// and optional static network_data.json (for zero-DHCP virtual media boot).
//
// When opts.BaseISOURL points to a bootable marto-agent.iso (either a local path or
// an HTTP(S) URL), marto caches the base ISO once and writes a tiny per-node overlay
// manifest so /media/nodes/{uuid}/boot.iso streams a real El Torito BIOS+UEFI bootable
// ISO with per-node cmdline & /marto/config.json patched in-place (zero disk duplication).
// If BaseISOURL points to a stock upstream IPA ISO without marto patch slots, it serves
// the cached IPA ISO directly. When BaseISOURL is empty, it falls back to building a
// minimal data ISO9660 image.
func (m *Manager) BuildBootISO(ctx context.Context, opts BootISOOptions) (string, error) {
	if baseRef := strings.TrimSpace(opts.BaseISOURL); baseRef != "" {
		basePath, cachedURL, err := m.resolveBaseBootISO(ctx, baseRef)
		if err != nil {
			return "", fmt.Errorf("resolve base boot ISO %q: %w", baseRef, err)
		}
		slots, err := InspectBootISO(basePath)
		if err == nil {
			patches, err := BuildBootISOPatches(slots, opts)
			if err != nil {
				return "", err
			}
			ovBytes, err := json.Marshal(BootISOOverlay{
				BasePath: basePath,
				Patches:  patches,
			})
			if err != nil {
				return "", err
			}
			if m.blobStore != nil {
				if err := m.blobStore.SaveNodeMedia(ctx, opts.NodeUUID, "boot-overlay.json", ovBytes); err != nil {
					return "", err
				}
				return m.baseURL + "/nodes/" + opts.NodeUUID + "/boot.iso", nil
			}
			nodeDir := filepath.Join(m.rootDir, "nodes", opts.NodeUUID)
			if err := os.MkdirAll(nodeDir, 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(nodeDir, "boot-overlay.json"), ovBytes, 0o644); err != nil {
				return "", err
			}
			return m.baseURL + "/nodes/" + opts.NodeUUID + "/boot.iso", nil
		}
		if !errors.Is(err, ErrNoPatchSlots) {
			return "", fmt.Errorf("inspect base boot ISO: %w", err)
		}
		// Stock upstream IPA ISO (no marto patch slots): serve cached image directly.
		if cachedURL != "" {
			return cachedURL, nil
		}
		return baseRef, nil
	}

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

func (m *Manager) resolveBaseBootISO(ctx context.Context, ref string) (localPath, servedURL string, err error) {
	if strings.HasPrefix(ref, "file://") {
		p := strings.TrimPrefix(ref, "file://")
		if _, err := os.Stat(p); err != nil {
			return "", "", err
		}
		return p, "", nil
	}
	if !strings.HasPrefix(ref, "http://") && !strings.HasPrefix(ref, "https://") {
		if _, err := os.Stat(ref); err != nil {
			return "", "", err
		}
		return ref, "", nil
	}
	servedURL, err = m.EnsureCachedImage(ctx, ref, "", "")
	if err != nil {
		return "", "", err
	}
	fileName := strings.TrimPrefix(servedURL, m.baseURL+"/images/")
	return filepath.Join(m.rootDir, "images", fileName), servedURL, nil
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
