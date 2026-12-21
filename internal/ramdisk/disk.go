package ramdisk

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/md5" //nolint:gosec // legacy Ironic checksum compatibility
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
)

const metadataWipeBytes = 1 << 20 // 1 MiB at head (MBR + primary GPT) and tail (backup GPT)

// DiskOps executes block-device wiping, streaming OS image writes, configdrive
// writing, and bootloader installation.
type DiskOps struct {
	HTTPClient *http.Client
	DryRunCmds bool // Skip OS-level efibootmgr/partprobe/poweroff execs in non-Linux/test runs
}

func NewDiskOps(cli *http.Client) *DiskOps {
	if cli == nil {
		cli = http.DefaultClient
	}
	return &DiskOps{HTTPClient: cli}
}

// EraseDeviceMetadata zeroes the first 1 MiB and last 1 MiB of devicePath
// (destroying MBR, primary GPT, and backup GPT signatures) in pure Go.
func (d *DiskOps) EraseDeviceMetadata(devicePath string) error {
	f, err := os.OpenFile(devicePath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s for metadata wipe: %w", devicePath, err)
	}
	defer f.Close()

	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return fmt.Errorf("seek end %s: %w", devicePath, err)
	}

	zeros := make([]byte, metadataWipeBytes)
	headLen := int64(len(zeros))
	if size < headLen {
		headLen = size
	}
	if _, err := f.WriteAt(zeros[:headLen], 0); err != nil {
		return fmt.Errorf("wipe head of %s: %w", devicePath, err)
	}
	if size > headLen {
		tailOffset := size - headLen
		if _, err := f.WriteAt(zeros[:headLen], tailOffset); err != nil {
			return fmt.Errorf("wipe tail of %s: %w", devicePath, err)
		}
	}
	return f.Sync()
}

// EraseDevice runs blkdiscard when available on Linux, then wipes metadata.
func (d *DiskOps) EraseDevice(ctx context.Context, devicePath string) error {
	if !d.DryRunCmds {
		if path, err := exec.LookPath("blkdiscard"); err == nil {
			_ = exec.CommandContext(ctx, path, devicePath).Run()
		}
	}
	return d.EraseDeviceMetadata(devicePath)
}

// StreamImageToDevice downloads imageURL over HTTP(S), computes its checksum on the fly,
// auto-decompresses gzip streams, and writes directly to devicePath without buffering
// the full image in RAM.
func (d *DiskOps) StreamImageToDevice(ctx context.Context, imageURL, checksum, checksumAlgo, devicePath string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := d.HTTPClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("fetch image %s: %w", imageURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("fetch image %s returned HTTP %d", imageURL, resp.StatusCode)
	}

	var src io.Reader = resp.Body
	var hasher hash.Hash
	if strings.TrimSpace(checksum) != "" {
		hasher, err = newHasher(checksum, checksumAlgo)
		if err != nil {
			return 0, err
		}
		src = io.TeeReader(resp.Body, hasher)
	}

	// Peek first 2 bytes to auto-detect gzip-compressed raw images (0x1f 0x8b).
	br := bufio.NewReaderSize(src, 256<<10)
	magic, err := br.Peek(2)
	var stream io.Reader = br
	var gz *gzip.Reader
	if err == nil && len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err = gzip.NewReader(br)
		if err != nil {
			return 0, fmt.Errorf("open gzip image stream: %w", err)
		}
		defer gz.Close()
		stream = gz
	}

	out, err := os.OpenFile(devicePath, os.O_RDWR, 0)
	if err != nil {
		return 0, fmt.Errorf("open target device %s: %w", devicePath, err)
	}
	defer out.Close()

	buf := make([]byte, 1<<20) // 1 MiB streaming buffer
	written, err := io.CopyBuffer(out, stream, buf)
	if err != nil {
		return written, fmt.Errorf("write image to %s: %w", devicePath, err)
	}
	// Drain any remaining compressed trailer bytes so checksum covers the complete HTTP body.
	_, _ = io.Copy(io.Discard, br)

	if hasher != nil {
		got := hex.EncodeToString(hasher.Sum(nil))
		want := strings.ToLower(strings.TrimSpace(checksum))
		if got != want {
			return written, fmt.Errorf("image checksum mismatch: got %s, want %s", got, want)
		}
	}
	if err := out.Sync(); err != nil {
		return written, err
	}
	if !d.DryRunCmds {
		if path, err := exec.LookPath("partprobe"); err == nil {
			_ = exec.CommandContext(ctx, path, devicePath).Run()
		}
	}
	return written, nil
}

// WriteConfigDrive downloads a config-2 ISO and writes it to the end of devicePath
// (or a dedicated configdrive partition if present).
func (d *DiskOps) WriteConfigDrive(ctx context.Context, configDriveURL, devicePath string) error {
	if strings.TrimSpace(configDriveURL) == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, configDriveURL, nil)
	if err != nil {
		return err
	}
	resp, err := d.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch configdrive %s: %w", configDriveURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("fetch configdrive %s returned HTTP %d", configDriveURL, resp.StatusCode)
	}
	cdBytes, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	f, err := os.OpenFile(devicePath, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if int64(len(cdBytes)) > size {
		return fmt.Errorf("configdrive (%d bytes) exceeds target device size (%d bytes)", len(cdBytes), size)
	}
	// Reserve last 64 MiB (or exact aligned tail) for config-2 ISO when writing to raw block device.
	offset := size - int64(len(cdBytes))
	if _, err := f.WriteAt(cdBytes, offset); err != nil {
		return err
	}
	return f.Sync()
}

// InstallBootloader configures UEFI boot entries via efibootmgr (for uefi mode)
// or GRUB (for legacy bios mode) when running inside a real Linux initramfs.
func (d *DiskOps) InstallBootloader(ctx context.Context, devicePath, bootMode string) error {
	if d.DryRunCmds {
		return nil
	}
	if strings.EqualFold(bootMode, "bios") {
		if path, err := exec.LookPath("grub-install"); err == nil {
			return exec.CommandContext(ctx, path, devicePath).Run()
		}
		return nil
	}
	if path, err := exec.LookPath("efibootmgr"); err == nil {
		_ = exec.CommandContext(ctx, path, "--create", "--disk", devicePath, "--part", "1", "--label", "marto-os", "--loader", `\EFI\BOOT\BOOTX64.EFI`).Run()
	}
	return nil
}

func newHasher(checksum, algo string) (hash.Hash, error) {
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
