package media

import "context"

// ConfigDriveInput holds cloud-init metadata payloads sent by Metal3 BMO.
type ConfigDriveInput struct {
	MetaData    []byte
	UserData    []byte
	NetworkData []byte
	RawISO      []byte // Pre-built ISO9660/gzipped payload if provided directly by BMO
}

// BootISOOptions configures per-node dynamic IPA / marto-agent virtual media ISO creation.
type BootISOOptions struct {
	BaseISOURL  string   // Optional base bootable ISO URL or local file path (e.g. marto-agent.iso)
	NodeUUID    string
	APIURL      string
	KernelArgs  []string
	CACertPEM   []byte
	NetworkData []byte
}

// Service manages virtual media HTTPS serving, image caching, configdrive ISO9660
// generation, and dynamic per-node IPA boot ISO creation.
type Service interface {
	EnsureCachedImage(ctx context.Context, sourceURL, checksum, checksumAlgo string) (servedURL string, err error)
	BuildConfigDriveISO(ctx context.Context, nodeUUID string, input ConfigDriveInput) (servedURL string, err error)
	BuildBootISO(ctx context.Context, opts BootISOOptions) (servedURL string, err error)
	CleanupNodeMedia(ctx context.Context, nodeUUID string) error
}
