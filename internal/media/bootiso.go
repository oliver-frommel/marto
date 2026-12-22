package media

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

const (
	// CmdlineSentinelBegin and CmdlineSentinelEnd delimit the fixed-size kernel
	// cmdline patch slot inside /boot/grub/grub.cfg of marto-agent.iso.
	CmdlineSentinelBegin = "# MARTO_CMDLINE_BEGIN\n"
	CmdlineSentinelEnd   = "\n# MARTO_CMDLINE_END"

	// ConfigMagic identifies the fixed-size /marto/config.json patch slot inside
	// marto-agent.iso. The slot is valid JSON both before and after patching.
	ConfigMagic       = "MARTO_BOOT_CONFIG_V1"
	configMagicPrefix = `{"marto_config_magic":"MARTO_BOOT_CONFIG_V1"`
)

// ErrNoPatchSlots indicates an ISO does not contain marto-agent patch slots
// (for example, a stock upstream OpenStack IPA ISO).
var ErrNoPatchSlots = errors.New("iso does not contain marto boot patch slots")

// BootNodeConfig is the per-node configuration JSON patched into /marto/config.json
// inside marto-agent.iso and read by marto-agent on boot.
type BootNodeConfig struct {
	Magic       string          `json:"marto_config_magic"`
	SlotBytes   int             `json:"slot_bytes,omitempty"`
	NodeUUID    string          `json:"node_uuid,omitempty"`
	APIURL      string          `json:"api_url,omitempty"`
	KernelArgs  []string        `json:"kernel_args,omitempty"`
	CACertPEM   string          `json:"ca_cert_pem,omitempty"`
	NetworkData json.RawMessage `json:"network_data,omitempty"`
}

// BytePatch represents a fixed-length byte replacement at an exact offset in a base ISO.
type BytePatch struct {
	Offset int64  `json:"offset"`
	Data   []byte `json:"data"`
}

// BootISOSlots records the discovered fixed-size patch slots inside a base marto-agent.iso.
type BootISOSlots struct {
	FileSize      int64
	CmdlineOffset int64
	CmdlineLength int
	ConfigOffset  int64
	ConfigLength  int
}

// BootISOOverlay is the tiny per-node manifest persisted in BlobStore / disk so
// marto serves per-node bootable ISOs via zero-copy overlay streaming over a single
// shared base marto-agent.iso.
type BootISOOverlay struct {
	BasePath string      `json:"base_path"`
	Patches  []BytePatch `json:"patches"`
}

// InspectBootISO scans a base ISO file for marto-agent's fixed-size GRUB cmdline
// and /marto/config.json patch slots.
func InspectBootISO(isoPath string) (*BootISOSlots, error) {
	f, err := os.Open(isoPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return InspectBootISOReader(f, info.Size())
}

// InspectBootISOReader scans an io.ReaderAt of size fileSize for marto patch slots
// in streaming chunks so large ISOs don't need to be read entirely into memory.
func InspectBootISOReader(r io.ReaderAt, fileSize int64) (*BootISOSlots, error) {
	const (
		chunkSize = 4 << 20 // 4 MiB
		overlap   = 128 << 10
	)
	slots := &BootISOSlots{
		FileSize:      fileSize,
		CmdlineOffset: -1,
		ConfigOffset:  -1,
	}

	buf := make([]byte, chunkSize+overlap)
	beginMarker := []byte(CmdlineSentinelBegin)
	endMarker := []byte(CmdlineSentinelEnd)
	cfgMarker := []byte(configMagicPrefix)

	var pos int64
	for pos < fileSize {
		readLen := int64(len(buf))
		if pos+readLen > fileSize {
			readLen = fileSize - pos
		}
		n, err := r.ReadAt(buf[:readLen], pos)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		window := buf[:n]

		if slots.CmdlineOffset < 0 {
			if idx := bytes.Index(window, beginMarker); idx >= 0 {
				bodyStart := idx + len(beginMarker)
				if endIdx := bytes.Index(window[bodyStart:], endMarker); endIdx >= 0 {
					slots.CmdlineOffset = pos + int64(bodyStart)
					slots.CmdlineLength = endIdx
				}
			}
		}

		if slots.ConfigOffset < 0 {
			if idx := bytes.Index(window, cfgMarker); idx >= 0 {
				rest := window[idx:]
				if closeIdx := bytes.IndexByte(rest, '}'); closeIdx > 0 {
					var hdr struct {
						Magic     string `json:"marto_config_magic"`
						SlotBytes int    `json:"slot_bytes"`
					}
					if json.Unmarshal(rest[:closeIdx+1], &hdr) == nil && hdr.Magic == ConfigMagic && hdr.SlotBytes >= closeIdx+1 {
						slots.ConfigOffset = pos + int64(idx)
						slots.ConfigLength = hdr.SlotBytes
					}
				}
			}
		}

		if slots.CmdlineOffset >= 0 && slots.ConfigOffset >= 0 {
			break
		}
		if pos+int64(n) >= fileSize {
			break
		}
		pos += chunkSize
	}

	if slots.CmdlineOffset < 0 && slots.ConfigOffset < 0 {
		return nil, ErrNoPatchSlots
	}
	return slots, nil
}

// BuildBootISOPatches constructs exact-length BytePatches for the given node options
// against the discovered slots of a base marto-agent.iso.
func BuildBootISOPatches(slots *BootISOSlots, opts BootISOOptions) ([]BytePatch, error) {
	if slots == nil {
		return nil, ErrNoPatchSlots
	}
	var patches []BytePatch

	if slots.CmdlineOffset >= 0 && slots.CmdlineLength > 0 {
		args := buildSanitizedKernelArgs(opts)
		line := fmt.Sprintf(`set marto_extra_args="%s"`, strings.Join(args, " "))
		if len(line) > slots.CmdlineLength {
			return nil, fmt.Errorf("kernel cmdline (%d bytes) exceeds ISO slot (%d bytes)", len(line), slots.CmdlineLength)
		}
		padded := make([]byte, slots.CmdlineLength)
		for i := range padded {
			padded[i] = ' '
		}
		copy(padded, line)
		patches = append(patches, BytePatch{
			Offset: slots.CmdlineOffset,
			Data:   padded,
		})
	}

	if slots.ConfigOffset >= 0 && slots.ConfigLength > 0 {
		cfg := BootNodeConfig{
			Magic:      ConfigMagic,
			SlotBytes:  slots.ConfigLength,
			NodeUUID:   opts.NodeUUID,
			APIURL:     opts.APIURL,
			KernelArgs: buildSanitizedKernelArgs(opts),
			CACertPEM:  string(opts.CACertPEM),
		}
		if len(opts.NetworkData) > 0 && json.Valid(opts.NetworkData) {
			cfg.NetworkData = json.RawMessage(opts.NetworkData)
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			return nil, fmt.Errorf("marshal boot config: %w", err)
		}
		if len(raw)+1 > slots.ConfigLength {
			return nil, fmt.Errorf("marto boot config (%d bytes) exceeds ISO slot (%d bytes)", len(raw)+1, slots.ConfigLength)
		}
		padded := make([]byte, slots.ConfigLength)
		for i := range padded {
			padded[i] = ' '
		}
		copy(padded, raw)
		padded[len(padded)-1] = '\n'
		patches = append(patches, BytePatch{
			Offset: slots.ConfigOffset,
			Data:   padded,
		})
	}

	sort.Slice(patches, func(i, j int) bool {
		return patches[i].Offset < patches[j].Offset
	})
	return patches, nil
}

func buildSanitizedKernelArgs(opts BootISOOptions) []string {
	out := make([]string, 0, len(opts.KernelArgs)+2)
	hasAPI := false
	hasNode := false
	for _, a := range opts.KernelArgs {
		clean := sanitizeKernelArg(a)
		if clean == "" {
			continue
		}
		if strings.HasPrefix(clean, "ipa-api-url=") {
			hasAPI = true
		}
		if strings.HasPrefix(clean, "marto-node-uuid=") {
			hasNode = true
		}
		out = append(out, clean)
	}
	if !hasAPI && opts.APIURL != "" {
		out = append(out, "ipa-api-url="+sanitizeKernelArg(opts.APIURL))
	}
	if !hasNode && opts.NodeUUID != "" {
		out = append(out, "marto-node-uuid="+sanitizeKernelArg(opts.NodeUUID))
	}
	return out
}

func sanitizeKernelArg(s string) string {
	s = strings.TrimSpace(s)
	// Prevent breaking out of GRUB double-quoted string or injecting newlines.
	s = strings.ReplaceAll(s, `"`, "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "$", "")
	return s
}

// OverlayReader implements io.ReadSeeker over a base io.ReaderAt with fixed-length
// byte patches overlaid transparently on read. This enables zero-copy per-node
// bootable ISO serving with full HTTP Range support via http.ServeContent.
type OverlayReader struct {
	base    io.ReaderAt
	size    int64
	pos     int64
	patches []BytePatch
}

// NewOverlayReader wraps base (of total length size) with sorted byte patches.
func NewOverlayReader(base io.ReaderAt, size int64, patches []BytePatch) *OverlayReader {
	cp := make([]BytePatch, len(patches))
	copy(cp, patches)
	sort.Slice(cp, func(i, j int) bool {
		return cp[i].Offset < cp[j].Offset
	})
	return &OverlayReader{
		base:    base,
		size:    size,
		patches: cp,
	}
}

func (o *OverlayReader) Read(p []byte) (int, error) {
	if o.pos >= o.size {
		return 0, io.EOF
	}
	if int64(len(p)) > o.size-o.pos {
		p = p[:o.size-o.pos]
	}
	n, err := o.base.ReadAt(p, o.pos)
	if n > 0 {
		readStart := o.pos
		readEnd := o.pos + int64(n)
		for _, patch := range o.patches {
			pStart := patch.Offset
			pEnd := patch.Offset + int64(len(patch.Data))
			if pEnd <= readStart || pStart >= readEnd {
				continue
			}
			ovStart := max(readStart, pStart)
			ovEnd := min(readEnd, pEnd)
			copy(p[ovStart-readStart:ovEnd-readStart], patch.Data[ovStart-pStart:ovEnd-pStart])
		}
		o.pos += int64(n)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return n, err
	}
	if n == 0 && o.pos >= o.size {
		return 0, io.EOF
	}
	return n, nil
}

func (o *OverlayReader) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = o.pos + offset
	case io.SeekEnd:
		next = o.size + offset
	default:
		return 0, fmt.Errorf("invalid seek whence %d", whence)
	}
	if next < 0 {
		return 0, fmt.Errorf("negative seek position %d", next)
	}
	o.pos = next
	return o.pos, nil
}
