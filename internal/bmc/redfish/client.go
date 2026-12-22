package redfish

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/domain"
)

type transportKey struct {
	verifyCA   bool
	caCertPath string
}

// transportPool caches pooled *http.Transport instances per TLS configuration so
// Redfish calls reuse keep-alive TCP/TLS connections rather than churning sockets
// and exhausting conntrack/SNAT tables at 100-1,000+ BMCs.
type transportPool struct {
	mu         sync.Mutex
	transports map[transportKey]*http.Transport
}

func newTransportPool() *transportPool {
	return &transportPool{
		transports: make(map[transportKey]*http.Transport),
	}
}

func (p *transportPool) get(ep bmc.Endpoint, timeout time.Duration) (http.RoundTripper, error) {
	key := transportKey{verifyCA: ep.VerifyCA, caCertPath: ep.CACertPath}
	p.mu.Lock()
	defer p.mu.Unlock()

	if tr, ok := p.transports[key]; ok {
		return tr, nil
	}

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

	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   4, // Respect Dell iDRAC per-BMC connection limits
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     false, // Many BMCs have buggy HTTP/2 framing
	}
	p.transports[key] = tr
	return tr, nil
}

type sessionKey struct {
	baseURL  string
	username string
}

type cachedSession struct {
	token      string
	sessionURI string
	basicOnly  bool
	createdAt  time.Time
}

// sessionCache caches Redfish X-Auth-Token sessions per BMC so Dell iDRACs do not
// re-run PAM/Basic Auth on every request.
type sessionCache struct {
	mu       sync.RWMutex
	sessions map[sessionKey]*cachedSession
}

func newSessionCache() *sessionCache {
	return &sessionCache{
		sessions: make(map[sessionKey]*cachedSession),
	}
}

func (sc *sessionCache) get(baseURL, username string) (*cachedSession, bool) {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	s, ok := sc.sessions[sessionKey{baseURL: baseURL, username: username}]
	if !ok {
		return nil, false
	}
	cp := *s
	return &cp, true
}

func (sc *sessionCache) set(baseURL, username string, s *cachedSession) {
	sc.mu.Lock()
	sc.sessions[sessionKey{baseURL: baseURL, username: username}] = s
	sc.mu.Unlock()
}

func (sc *sessionCache) invalidate(baseURL, username string) {
	sc.mu.Lock()
	delete(sc.sessions, sessionKey{baseURL: baseURL, username: username})
	sc.mu.Unlock()
}

func (sc *sessionCache) drainAll() []struct {
	baseURL    string
	sessionURI string
	token      string
} {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	out := make([]struct {
		baseURL    string
		sessionURI string
		token      string
	}, 0, len(sc.sessions))
	for k, v := range sc.sessions {
		if v.token != "" && v.sessionURI != "" {
			out = append(out, struct {
				baseURL    string
				sessionURI string
				token      string
			}{baseURL: k.baseURL, sessionURI: v.sessionURI, token: v.token})
		}
	}
	clear(sc.sessions)
	return out
}

// Client is an OEM-aware Redfish HTTP client with connection pooling,
// X-Auth-Token session caching, and injectable Transport for fixture testing.
type Client struct {
	ep          bmc.Endpoint
	baseURL     string
	systemPath  string
	httpClient  *http.Client
	sessions    *sessionCache
	maxRetries  int
	baseBackoff time.Duration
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

func (d *Driver) newClient(ep bmc.Endpoint) (*Client, error) {
	baseURL, systemPath, err := ParseEndpointAddress(ep.Address, ep.SystemID)
	if err != nil {
		return nil, err
	}
	timeout := d.timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	tr := d.transport
	if tr == nil {
		tr, err = d.pool.get(ep, timeout)
		if err != nil {
			return nil, err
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
		sessions:    d.sessions,
		maxRetries:  d.httpRetries,
		baseBackoff: d.httpBackoff,
	}, nil
}

// ensureSession obtains or reuses a Redfish X-Auth-Token session when credentials are present.
// If the BMC does not support SessionService (404/405/501), it caches basicOnly=true and falls
// back cleanly to HTTP Basic Auth.
func (c *Client) ensureSession(ctx context.Context) (token string, useBasic bool) {
	if c.ep.Username == "" || c.sessions == nil {
		return "", c.ep.Username != ""
	}
	if s, ok := c.sessions.get(c.baseURL, c.ep.Username); ok {
		if s.basicOnly {
			return "", true
		}
		if s.token != "" {
			return s.token, false
		}
	}

	bodyBytes, _ := json.Marshal(map[string]string{
		"UserName": c.ep.Username,
		"Password": c.ep.Password,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/redfish/v1/SessionService/Sessions", bytes.NewReader(bodyBytes))
	if err != nil {
		return "", true
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OData-Version", "4.0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", true
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if tok := strings.TrimSpace(resp.Header.Get("X-Auth-Token")); tok != "" {
			c.sessions.set(c.baseURL, c.ep.Username, &cachedSession{
				token:      tok,
				sessionURI: resp.Header.Get("Location"),
				createdAt:  time.Now(),
			})
			return tok, false
		}
	}

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		c.sessions.set(c.baseURL, c.ep.Username, &cachedSession{basicOnly: true, createdAt: time.Now()})
	}
	return "", true
}

func (c *Client) do(ctx context.Context, method, path string, body any, headers map[string]string, out any) (http.Header, int, error) {
	retries := c.maxRetries
	if retries < 0 {
		retries = 0
	}
	backoff := c.baseBackoff
	if backoff <= 0 {
		backoff = 200 * time.Millisecond
	}

	var (
		hdr    http.Header
		status int
		err    error
	)
	for attempt := 0; attempt <= retries; attempt++ {
		hdr, status, err = c.doAttempt(ctx, method, path, body, headers, out, true)
		if err == nil {
			return hdr, status, nil
		}
		if ctx.Err() != nil || attempt == retries || !isRetryableRedfishError(status, err) {
			return hdr, status, err
		}
		wait := backoff << attempt
		if wait > 5*time.Second {
			wait = 5 * time.Second
		}
		if hdr != nil {
			if ra := strings.TrimSpace(hdr.Get("Retry-After")); ra != "" {
				if sec, convErr := strconv.Atoi(ra); convErr == nil && sec > 0 {
					if d := time.Duration(sec) * time.Second; d < 5*time.Second {
						wait = d
					} else {
						wait = 5 * time.Second
					}
				}
			}
		}
		if sleepErr := sleepContext(ctx, wait); sleepErr != nil {
			return hdr, status, sleepErr
		}
	}
	return hdr, status, err
}

func isRetryableRedfishError(status int, err error) bool {
	switch status {
	case http.StatusTooManyRequests,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	case 0:
		// Network / transport failure (EOF, TCP reset, transient timeout).
		return err != nil
	default:
		return false
	}
}

func (c *Client) doAttempt(ctx context.Context, method, path string, body any, headers map[string]string, out any, allowReauth bool) (http.Header, int, error) {
	target := path
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		if !strings.HasPrefix(target, "/") {
			target = "/" + target
		}
		target = c.baseURL + target
	}

	var rawBody []byte
	if body != nil {
		var err error
		rawBody, err = json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
	}

	var reader io.Reader
	if rawBody != nil {
		reader = bytes.NewReader(rawBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OData-Version", "4.0")
	if rawBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	token, useBasic := c.ensureSession(ctx)
	if token != "" {
		req.Header.Set("X-Auth-Token", token)
	} else if useBasic {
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

	// If a cached X-Auth-Token expired on the BMC (401), invalidate and re-authenticate once.
	if resp.StatusCode == http.StatusUnauthorized && token != "" && allowReauth && c.sessions != nil {
		c.sessions.invalidate(c.baseURL, c.ep.Username)
		return c.doAttempt(ctx, method, path, body, headers, out, false)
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
