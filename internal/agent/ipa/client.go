package ipa

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sarcastic-metal/sarcastic/internal/agent"
)

// Client communicates with an in-band Ironic Python Agent (IPA) ramdisk
// over its REST command API (<callback_url>/v1/commands).
type Client struct {
	httpClient   *http.Client
	pollInterval time.Duration
}

// Option configures the IPA Client.
type Option func(*Client)

func WithTransport(tr http.RoundTripper) Option {
	return func(c *Client) { c.httpClient.Transport = tr }
}

func WithPollInterval(d time.Duration) Option {
	return func(c *Client) { c.pollInterval = d }
}

func NewClient(opts ...Option) *Client {
	c := &Client{
		httpClient: &http.Client{
			Timeout: 60 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // IPA uses ephemeral self-signed certs
			},
		},
		pollInterval: 2 * time.Second,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

func (c *Client) endpoint(callbackURL, path, token string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(callbackURL), "/")
	if base == "" {
		return "", fmt.Errorf("empty IPA callback_url")
	}
	u, err := url.Parse(base + path)
	if err != nil {
		return "", err
	}
	if token != "" {
		q := u.Query()
		q.Set("agent_token", token)
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

func (c *Client) do(ctx context.Context, method, rawURL, token string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, r)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Agent-Token", token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("ipa %s %s: %w", method, rawURL, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ipa %s %s returned HTTP %d: %s", method, rawURL, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode ipa response: %w", err)
		}
	}
	return nil
}

// ExecuteCommand dispatches a command to IPA and polls until it finishes or ctx is cancelled.
func (c *Client) ExecuteCommand(ctx context.Context, callbackURL, token, name string, params map[string]any) (*agent.CommandResult, error) {
	u, err := c.endpoint(callbackURL, "/v1/commands", token)
	if err != nil {
		return nil, err
	}
	if params == nil {
		params = map[string]any{}
	}
	payload := map[string]any{
		"name":   name,
		"params": params,
	}

	var res agent.CommandResult
	if err := c.do(ctx, http.MethodPost, u, token, payload, &res); err != nil {
		return nil, err
	}
	if res.CommandStatus == "SUCCEEDED" {
		return &res, nil
	}
	if res.CommandStatus == "FAILED" {
		return &res, fmt.Errorf("ipa command %q failed: %v", name, res.CommandError)
	}
	if res.ID == "" {
		return &res, nil
	}

	// Poll /v1/commands until terminal status or cancellation (supports abort 1.110).
	ticker := time.NewTicker(c.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			cmds, err := c.ListCommands(ctx, callbackURL, token)
			if err != nil {
				return nil, err
			}
			for i := range cmds {
				if cmds[i].ID == res.ID {
					switch cmds[i].CommandStatus {
					case "SUCCEEDED":
						return &cmds[i], nil
					case "FAILED":
						return &cmds[i], fmt.Errorf("ipa command %q failed: %v", name, cmds[i].CommandError)
					}
				}
			}
		}
	}
}

func (c *Client) ListCommands(ctx context.Context, callbackURL, token string) ([]agent.CommandResult, error) {
	u, err := c.endpoint(callbackURL, "/v1/commands", token)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Commands []agent.CommandResult `json:"commands"`
	}
	if err := c.do(ctx, http.MethodGet, u, token, nil, &resp); err != nil {
		return nil, err
	}
	return resp.Commands, nil
}

func (c *Client) GetCleanSteps(ctx context.Context, callbackURL, token string) ([]map[string]any, error) {
	res, err := c.ExecuteCommand(ctx, callbackURL, token, "clean.get_clean_steps", nil)
	if err != nil {
		return nil, err
	}
	return extractSteps(res.CommandResult, "clean_steps"), nil
}

func (c *Client) GetDeploySteps(ctx context.Context, callbackURL, token string) ([]map[string]any, error) {
	res, err := c.ExecuteCommand(ctx, callbackURL, token, "deploy.get_deploy_steps", nil)
	if err != nil {
		return nil, err
	}
	return extractSteps(res.CommandResult, "deploy_steps"), nil
}

func extractSteps(result map[string]any, key string) []map[string]any {
	if result == nil {
		return nil
	}
	raw, ok := result[key].([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
