package redfish

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/sarcastic-metal/sarcastic/internal/bmc"
	"github.com/sarcastic-metal/sarcastic/internal/domain"
)

// Client is a focused, OEM-aware Redfish HTTP client with injectable Transport
// for deterministic testing against recorded Dell iDRAC / sushy-tools fixtures.
type Client struct {
	ep         bmc.Endpoint
	baseURL    string
	systemPath string
	httpClient *http.Client
}

// ParseEndpointAddress normalizes Metal3 BMO / Ironic Redfish addresses such as:
//   - https://10.0.0.10
//   - redfish+https://10.0.0.10/redfish/v1/Systems/System.Embedded.1
//   - idrac-redfish://10.0.0.10/redfish/v1/Systems/System.Embedded.1
//   - redfish-virtualmedia://10.0.0.10:8443/redfish/v1/Systems/1
func ParseEndpointAddress(rawAddr, explicitSystemID string) (baseURL, systemPath string, err error) {
	addr := strings.TrimSpace(rawAddr)
	if addr == "" {
		return "", "", domain.BadRequest("missing driver_info.redfish_address")
	}

	// Map Metal3 / Ironic scheme prefixes to http/https.
	switch {
	case strings.HasPrefix(addr, "redfish+http://"):
		addr = "http://" + strings.TrimPrefix(addr, "redfish+http://")
	case strings.HasPrefix(addr, "redfish+https://"):
		addr = "https://" + strings.TrimPrefix(addr, "redfish+https://")
	case strings.HasPrefix(addr, "idrac-redfish+http://"):
		addr = "http://" + strings.TrimPrefix(addr, "idrac-redfish+http://")
	case strings.HasPrefix(addr, "idrac-redfish+https://"):
		addr = "https://" + strings.TrimPrefix(addr, "idrac-redfish+https://")
	case strings.HasPrefix(addr, "idrac-redfish://"):
		addr = "https://" + strings.TrimPrefix(addr, "idrac-redfish://")
	case strings.HasPrefix(addr, "redfish-virtualmedia+http://"):
		addr = "http://" + strings.TrimPrefix(addr, "redfish-virtualmedia+http://")
	case strings.HasPrefix(addr, "redfish-virtualmedia+https://"):
		addr = "https://" + strings.TrimPrefix(addr, "redfish-virtualmedia+https://")
	case strings.HasPrefix(addr, "redfish-virtualmedia://"):
		addr = "https://" + strings.TrimPrefix(addr, "redfish-virtualmedia://")
	case strings.HasPrefix(addr, "redfish://"):
		addr = "https://" + strings.TrimPrefix(addr, "redfish://")
	case !strings.Contains(addr, "://"):
		addr = "https://" + addr
	}

	u, err := url.Parse(addr)
	if err != nil || u.Host == "" {
		return "", "", domain.BadRequest("invalid redfish_address %q", rawAddr)
	}
	baseURL = u.Scheme + "://" + u.Host

	if explicitSystemID != "" {
		if strings.HasPrefix(explicitSystemID, "/") {
			systemPath = explicitSystemID
		} else {
			systemPath = "/redfish/v1/Systems/" + explicitSystemID
		}
	} else if u.Path != "" && u.Path != "/" {
		systemPath = strings.TrimRight(u.Path, "/")
	}
	return baseURL, systemPath, nil
}

func newClient(ep bmc.Endpoint, baseTransport http.RoundTripper, timeout time.Duration) (*Client, error) {
	baseURL, systemPath, err := ParseEndpointAddress(ep.Address, ep.SystemID)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	tr := baseTransport
	if tr == nil {
		tlsCfg := &tls.Config{
			InsecureSkipVerify: !ep.VerifyCA, //nolint:gosec // controlled by node driver_info.redfish_verify_ca
		}
		if ep.VerifyCA && ep.CACertPath != "" {
			pemBytes, err := os.ReadFile(ep.CACertPath)
			if err != nil {
				return nil, fmt.Errorf("read redfish CA cert %q: %w", ep.CACertPath, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pemBytes) {
				return nil, fmt.Errorf("invalid PEM in redfish CA cert %q", ep.CACertPath)
			}
			tlsCfg.RootCAs = pool
		}
		tr = &http.Transport{
			TLSClientConfig:       tlsCfg,
			ResponseHeaderTimeout: timeout,
		}
	}

	return &Client{
		ep:         ep,
		baseURL:    baseURL,
		systemPath: systemPath,
		httpClient: &http.Client{
			Transport: tr,
			Timeout:   timeout,
		},
	}, nil
}

func (c *Client) do(ctx context.Context, method, path string, body any, headers map[string]string, out any) (http.Header, int, error) {
	target := path
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		if !strings.HasPrefix(target, "/") {
			target = "/" + target
		}
		target = c.baseURL + target
	}

	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OData-Version", "4.0")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.ep.Username != "" {
		req.SetBasicAuth(c.ep.Username, c.ep.Password)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("redfish %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.Header, resp.StatusCode, err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.Header, resp.StatusCode, fmt.Errorf("redfish %s %s returned HTTP %d: %s",
			method, path, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return resp.Header, resp.StatusCode, fmt.Errorf("decode redfish %s %s: %w", method, path, err)
		}
	}
	return resp.Header, resp.StatusCode, nil
}

func (c *Client) get(ctx context.Context, path string, out any) (http.Header, error) {
	hdr, _, err := c.do(ctx, http.MethodGet, path, nil, nil, out)
	return hdr, err
}

func (c *Client) post(ctx context.Context, path string, body, out any) (http.Header, int, error) {
	return c.do(ctx, http.MethodPost, path, body, nil, out)
}

func (c *Client) patch(ctx context.Context, path string, body any, etag string, out any) (http.Header, int, error) {
	headers := map[string]string{}
	if etag != "" {
		headers["If-Match"] = etag
	}
	return c.do(ctx, http.MethodPatch, path, body, headers, out)
}

type odataID struct {
	ODataID string `json:"@odata.id"`
}

type collection struct {
	Members []odataID `json:"Members"`
}

// resolveSystemPath discovers /redfish/v1/Systems/{id} if not explicitly provided.
func (c *Client) resolveSystemPath(ctx context.Context) (string, error) {
	if c.systemPath != "" {
		return c.systemPath, nil
	}
	var col collection
	if _, err := c.get(ctx, "/redfish/v1/Systems", &col); err != nil {
		return "", err
	}
	if len(col.Members) == 0 {
		return "", fmt.Errorf("redfish /redfish/v1/Systems returned no members")
	}
	c.systemPath = col.Members[0].ODataID
	return c.systemPath, nil
}

// resolveManagerPath discovers the primary Manager URI (e.g. /redfish/v1/Managers/iDRAC.Embedded.1).
func (c *Client) resolveManagerPath(ctx context.Context, sys *redfishSystem) (string, error) {
	if sys != nil && len(sys.Links.ManagedBy) > 0 && sys.Links.ManagedBy[0].ODataID != "" {
		return sys.Links.ManagedBy[0].ODataID, nil
	}
	var col collection
	if _, err := c.get(ctx, "/redfish/v1/Managers", &col); err != nil {
		return "", err
	}
	if len(col.Members) == 0 {
		return "", fmt.Errorf("redfish /redfish/v1/Managers returned no members")
	}
	return col.Members[0].ODataID, nil
}

// isIDRAC reports whether the target BMC is a Dell PowerEdge iDRAC.
func isIDRAC(ep bmc.Endpoint, sys *redfishSystem) bool {
	hint := strings.ToLower(ep.VendorHint)
	if strings.Contains(hint, "idrac") {
		return true
	}
	if sys != nil {
		mfr := strings.ToLower(sys.Manufacturer)
		if strings.Contains(mfr, "dell") || strings.Contains(sys.ODataID, "System.Embedded.1") {
			return true
		}
	}
	return false
}
