package credentialproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// VaultSource locates a bearer value in HashiCorp Vault. JWT is the run's Warp-signed identity
// token, which the proxy exchanges for a Vault token through the JWT auth method.
type VaultSource struct {
	Address    string `json:"address"`
	Namespace  string `json:"namespace,omitempty"`
	AuthMount  string `json:"auth_mount"`
	Role       string `json:"role"`
	SecretPath string `json:"secret_path"`
	Field      string `json:"field"`
	JWT        string `json:"jwt"`
}

type vaultToken struct {
	value   string
	renewAt time.Time
}

type vaultClient struct {
	http   *http.Client
	now    func() time.Time
	mu     sync.Mutex
	tokens map[string]vaultToken
}

func (c *vaultClient) read(ctx context.Context, src *VaultSource) (string, error) {
	key := strings.Join([]string{src.Address, src.Namespace, src.AuthMount, src.Role}, "\x00")
	token, err := c.token(ctx, key, src, false)
	if err != nil {
		return "", err
	}
	value, status, err := c.readSecret(ctx, src, token)
	if status == http.StatusForbidden {
		// The cached token may have been revoked or may have expired early.
		if token, err = c.token(ctx, key, src, true); err != nil {
			return "", err
		}
		value, _, err = c.readSecret(ctx, src, token)
	}
	return value, err
}

func (c *vaultClient) token(ctx context.Context, key string, src *VaultSource, forceLogin bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cached, ok := c.tokens[key]; ok && !forceLogin && c.now().Before(cached.renewAt) {
		return cached.value, nil
	}
	body, err := json.Marshal(map[string]string{"role": src.Role, "jwt": src.JWT})
	if err != nil {
		return "", err
	}
	var out struct {
		Auth struct {
			ClientToken   string `json:"client_token"`
			LeaseDuration int    `json:"lease_duration"`
		} `json:"auth"`
	}
	status, err := c.do(ctx, src, http.MethodPost, "auth/"+strings.Trim(src.AuthMount, "/")+"/login", "", body, &out)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK || out.Auth.ClientToken == "" {
		return "", fmt.Errorf("vault login at %s returned status %d", src.Address, status)
	}
	lease := time.Duration(out.Auth.LeaseDuration) * time.Second
	if lease <= 0 {
		lease = time.Hour
	}
	c.tokens[key] = vaultToken{value: out.Auth.ClientToken, renewAt: c.now().Add(lease * 3 / 4)}
	return out.Auth.ClientToken, nil
}

func (c *vaultClient) readSecret(ctx context.Context, src *VaultSource, token string) (string, int, error) {
	var out struct {
		Data map[string]any `json:"data"`
	}
	status, err := c.do(ctx, src, http.MethodGet, strings.Trim(src.SecretPath, "/"), token, nil, &out)
	if err != nil {
		return "", status, err
	}
	if status != http.StatusOK {
		return "", status, fmt.Errorf("vault read of %s returned status %d", src.SecretPath, status)
	}
	data := out.Data
	// KV version 2 nests the secret's keys one level deeper than KV version 1.
	if nested, ok := data["data"].(map[string]any); ok {
		data = nested
	}
	value, ok := data[src.Field].(string)
	if !ok || value == "" {
		return "", status, fmt.Errorf("vault secret %s has no string field %q", src.SecretPath, src.Field)
	}
	return value, status, nil
}

func (c *vaultClient) do(ctx context.Context, src *VaultSource, method, apiPath, token string, body []byte, out any) (int, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(src.Address, "/")+"/v1/"+apiPath, reader)
	if err != nil {
		return 0, errors.New("invalid vault request")
	}
	req.Header.Set("X-Vault-Request", "true")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if src.Namespace != "" {
		req.Header.Set("X-Vault-Namespace", src.Namespace)
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("vault request to %s failed", src.Address)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return resp.StatusCode, fmt.Errorf("invalid vault response from %s", src.Address)
	}
	return resp.StatusCode, nil
}
