package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// bifrostClient talks to Bifrost's management API (/api/...).
type bifrostClient struct {
	baseURL    string
	authHeader string
	authValue  string
	http       *http.Client
}

func newBifrostClient(cfg *Config) *bifrostClient {
	c := &bifrostClient{baseURL: cfg.BifrostURL, http: &http.Client{Timeout: 30 * time.Second}}
	if cfg.APIKey != "" {
		c.authHeader, c.authValue = authHeader(cfg)
	}
	return c
}

// authHeader returns the header that carries the API key. On Authorization a bare
// key becomes "Bearer <key>"; a value that already has a scheme is sent as is.
func authHeader(cfg *Config) (string, string) {
	name := cfg.APIKeyHeader
	if name == "" {
		name = "Authorization"
	}
	value := cfg.APIKey
	if strings.EqualFold(name, "Authorization") && !strings.Contains(value, " ") {
		value = "Bearer " + value
	}
	return name, value
}

// maxManagementBody caps what the client reads from a management response.
const maxManagementBody = 1 << 20

func (c *bifrostClient) do(ctx context.Context, method, path string, payload any) (int, []byte, error) {
	return c.doLimit(ctx, method, path, payload, maxManagementBody)
}

// doLimit is do with a cap of limit bytes on the response body. A body that
// reaches the cap is an error, since a truncated body would not parse.
func (c *bifrostClient) doLimit(ctx context.Context, method, path string, payload any, limit int64) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return 0, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.authHeader != "" {
		req.Header.Set(c.authHeader, c.authValue)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("%s %s: response is larger than %d MiB", method, strings.SplitN(path, "?", 2)[0], limit>>20)
	}
	return resp.StatusCode, data, err
}

// check confirms Bifrost is up and that the management API accepts our credentials.
func (c *bifrostClient) check(ctx context.Context, haveKey bool) error {
	status, _, err := c.do(ctx, http.MethodGet, "/health", nil)
	if err != nil {
		return fmt.Errorf("cannot reach Bifrost: %w", err)
	}
	if status != http.StatusOK {
		detail("warning: /health returned HTTP %d", status)
	}
	status, body, err := c.do(ctx, http.MethodGet, "/api/providers", nil)
	if err != nil {
		return err
	}
	switch {
	case (status == http.StatusUnauthorized || status == http.StatusForbidden) && !haveKey:
		return fmt.Errorf("Bifrost requires authentication (HTTP %d: %s): pass -api-key or set BIFROST_API_KEY", status, snippet(body))
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("Bifrost rejected the API key (HTTP %d): %s", status, snippet(body))
	case status/100 != 2:
		return fmt.Errorf("GET /api/providers returned HTTP %d: %s", status, snippet(body))
	}
	return nil
}

func keyPayload(k Key, model string) map[string]any {
	return map[string]any{
		"name":   k.Name,
		"value":  k.Value,
		"models": []string{model},
		"weight": k.Weight,
	}
}

func providerPayload(p *Provider, model string, allowPrivate bool) map[string]any {
	network := map[string]any{
		"base_url":                           p.BaseURL,
		"default_request_timeout_in_seconds": p.TimeoutSeconds,
		"max_retries":                        p.MaxRetries,
		"retry_backoff_initial":              500,
		"retry_backoff_max":                  5000,
	}
	if allowPrivate {
		// Bifrost refuses private-network base URLs unless the provider opts in.
		network["allow_private_network"] = true
	}
	keys := make([]map[string]any, len(p.Keys))
	for i, k := range p.Keys {
		keys[i] = keyPayload(k, model)
	}
	return map[string]any{
		"provider": p.Name,
		// Older Bifrost versions take keys here; newer ones ignore this field and
		// use the keys endpoint, which ensureKeys handles.
		"keys":                        keys,
		"network_config":              network,
		"concurrency_and_buffer_size": map[string]int{"concurrency": p.Concurrency, "buffer_size": p.BufferSize},
		"custom_provider_config":      map[string]any{"base_provider_type": "openai"},
	}
}

func isConflict(status int, body []byte) bool {
	return status == http.StatusConflict ||
		(status/100 == 4 && bytes.Contains(bytes.ToLower(body), []byte("already exists")))
}

// createProvider registers p as a custom OpenAI-compatible provider. A provider of
// the same name, left behind by an interrupted run, is replaced; it reports whether
// that happened.
func (c *bifrostClient) createProvider(ctx context.Context, p *Provider, model string, allowPrivate bool) (bool, error) {
	payload := providerPayload(p, model, allowPrivate)
	status, body, err := c.do(ctx, http.MethodPost, "/api/providers", payload)
	if err != nil {
		return false, err
	}
	replaced := false
	if isConflict(status, body) {
		if err := c.deleteProvider(ctx, p.Name); err != nil {
			return false, fmt.Errorf("replace existing provider %s: %w", p.Name, err)
		}
		replaced = true
		if status, body, err = c.do(ctx, http.MethodPost, "/api/providers", payload); err != nil {
			return replaced, err
		}
	}
	if status/100 != 2 {
		return replaced, fmt.Errorf("create provider %s: HTTP %d: %s", p.Name, status, snippet(body))
	}
	return replaced, nil
}

// checkCustomProvider fails when Bifrost stored p without its custom provider
// config, which means the build predates custom providers and cannot route to p.
func (c *bifrostClient) checkCustomProvider(ctx context.Context, p *Provider) error {
	status, body, err := c.do(ctx, http.MethodGet, "/api/providers/"+url.PathEscape(p.Name), nil)
	if err != nil {
		return err
	}
	var stored map[string]json.RawMessage
	if status != http.StatusOK || json.Unmarshal(body, &stored) != nil {
		return nil // nothing to judge by; the inference check will tell
	}
	if cpc, ok := stored["custom_provider_config"]; !ok || string(cpc) == "null" {
		return fmt.Errorf("this Bifrost build does not support custom providers, which the smoke test registers its mockers as; upgrade Bifrost")
	}
	return nil
}

// ensureKeys adds whichever of p's keys Bifrost does not hold yet. Bifrost versions
// without a per-provider keys endpoint took the keys with the provider itself.
func (c *bifrostClient) ensureKeys(ctx context.Context, p *Provider, model string) error {
	path := "/api/providers/" + url.PathEscape(p.Name) + "/keys"
	status, body, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return fmt.Errorf("list keys of %s: HTTP %d: %s", p.Name, status, snippet(body))
	}
	var list struct {
		Keys []struct {
			Name string `json:"name"`
		} `json:"keys"`
		Total *int `json:"total"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &list) != nil || list.Total == nil {
		return nil
	}
	have := make(map[string]bool, len(list.Keys))
	for _, k := range list.Keys {
		have[k.Name] = true
	}
	for _, k := range p.Keys {
		if have[k.Name] {
			continue
		}
		status, body, err := c.do(ctx, http.MethodPost, path, keyPayload(k, model))
		if err != nil {
			return err
		}
		if status/100 != 2 {
			return fmt.Errorf("add key %s: HTTP %d: %s", k.Name, status, snippet(body))
		}
	}
	return nil
}

// createVirtualKey creates a virtual key that may use every model and key of the
// given providers, returning its id and value. Bifrost 1.5+ denies by default and
// needs explicit wildcards; earlier versions reject the key_ids wildcard and allow
// everything when the lists are empty, so it retries without them.
func (c *bifrostClient) createVirtualKey(ctx context.Context, name string, providers []*Provider) (string, string, error) {
	build := func(wildcards bool) map[string]any {
		configs := make([]map[string]any, len(providers))
		for i, p := range providers {
			configs[i] = map[string]any{"provider": p.Name, "weight": 1}
			if wildcards {
				configs[i]["allowed_models"] = []string{"*"}
				configs[i]["key_ids"] = []string{"*"}
			}
		}
		return map[string]any{
			"name":             name,
			"description":      "Temporary key created by the bifrost-benchmarking smoke test",
			"provider_configs": configs,
		}
	}
	status, body, err := c.do(ctx, http.MethodPost, "/api/governance/virtual-keys", build(true))
	if err == nil && status/100 == 4 && status != http.StatusUnauthorized && status != http.StatusForbidden {
		status, body, err = c.do(ctx, http.MethodPost, "/api/governance/virtual-keys", build(false))
	}
	if err != nil {
		return "", "", err
	}
	if status/100 != 2 {
		return "", "", fmt.Errorf("create virtual key: HTTP %d: %s", status, snippet(body))
	}
	var resp struct {
		VirtualKey struct {
			ID    string          `json:"id"`
			Value json.RawMessage `json:"value"`
		} `json:"virtual_key"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || resp.VirtualKey.ID == "" {
		return "", "", fmt.Errorf("create virtual key: unexpected response: %s", snippet(body))
	}
	var value string
	if json.Unmarshal(resp.VirtualKey.Value, &value) != nil {
		var wrapped struct {
			Value string `json:"value"`
		}
		_ = json.Unmarshal(resp.VirtualKey.Value, &wrapped)
		value = wrapped.Value
	}
	if value == "" {
		return resp.VirtualKey.ID, "", fmt.Errorf("create virtual key: response carried no key value")
	}
	return resp.VirtualKey.ID, value, nil
}

func (c *bifrostClient) deleteVirtualKey(ctx context.Context, id string) error {
	status, body, err := c.do(ctx, http.MethodDelete, "/api/governance/virtual-keys/"+url.PathEscape(id), nil)
	if err != nil {
		return fmt.Errorf("delete virtual key: %w", err)
	}
	if status/100 != 2 && status != http.StatusNotFound {
		return fmt.Errorf("delete virtual key: HTTP %d: %s", status, snippet(body))
	}
	return nil
}

func (c *bifrostClient) deleteProvider(ctx context.Context, name string) error {
	status, body, err := c.do(ctx, http.MethodDelete, "/api/providers/"+url.PathEscape(name), nil)
	if err != nil {
		return fmt.Errorf("delete provider %s: %w", name, err)
	}
	if status/100 != 2 && status != http.StatusNotFound {
		return fmt.Errorf("delete provider %s: HTTP %d: %s", name, status, snippet(body))
	}
	return nil
}

// snippet shortens a response body for an error message, preferring the message
// field of a JSON error.
func snippet(body []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	msg := ""
	if json.Unmarshal(body, &e) == nil {
		msg = e.Error.Message
		if msg == "" {
			msg = e.Message
		}
	}
	if msg == "" {
		msg = strings.Join(strings.Fields(string(body)), " ")
	}
	if len(msg) > 300 {
		msg = msg[:300] + "..."
	}
	if msg == "" {
		msg = "(empty body)"
	}
	return msg
}
