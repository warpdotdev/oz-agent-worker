package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	credentialProxyClientTokenPath = "/internal/credential-proxy/client-token" // #nosec G101 -- URL path, not a credential.
	credentialProxyCAPath          = "/_internal/ca"
	credentialProxyBasicUsername   = "warp"

	credentialProxyRequestTimeout   = 10 * time.Second
	credentialProxyDialTimeout      = 15 * time.Second
	credentialProxyInitialRetryWait = 25 * time.Millisecond
	credentialProxyMaxRetryWait     = 400 * time.Millisecond
	credentialProxyRetryTimeout     = 5 * time.Second
	credentialProxyMaxResponseBytes = 64 * 1024
)

var defaultSystemCABundlePaths = []string{
	"/etc/ssl/cert.pem",                  // macOS / BSD / Alpine
	"/etc/ssl/certs/ca-certificates.crt", // Debian / Ubuntu / Gentoo
	"/etc/pki/tls/certs/ca-bundle.crt",   // RHEL / Fedora / CentOS
	"/etc/ssl/ca-bundle.pem",             // openSUSE
	"/etc/ssl/certs/ca-bundle.crt",       // legacy Linux
}

// ValidateCredentialProxyURL validates an operator-configured self-hosted
// warp-credential-proxy base URL and returns its normalized form.
func ValidateCredentialProxyURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid credential_proxy_url %q: %w", raw, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("invalid credential_proxy_url %q: scheme must be http or https", raw)
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("invalid credential_proxy_url %q: host is required", raw)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("invalid credential_proxy_url %q: userinfo is not allowed", raw)
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return nil, fmt.Errorf("invalid credential_proxy_url %q: path must be empty", raw)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("invalid credential_proxy_url %q: query and fragment are not allowed", raw)
	}
	parsed.Path = ""
	return parsed, nil
}

type credentialProxyConfig struct {
	ServerRootURL     string
	UpstreamProxyURL  *url.URL
	ExecutionAPIKey   string
	SystemCABundlePEM []byte
	HTTPClient        *http.Client
	InitialRetryWait  time.Duration
	RetryTimeout      time.Duration
}

type credentialProxyClientTokenResponse struct {
	Token          string    `json:"token"`
	ExpiresAt      time.Time `json:"expires_at"`
	CAFingerprints []string  `json:"ca_fingerprints"`
}

// credentialProxySetup holds the minted sandbox-lifetime client JWT and pinned
// CA trust bundle files prepared for one execution.
type credentialProxySetup struct {
	Token             string
	ProxyURLWithAuth  string
	PinnedFingerprint string

	upstreamURL    *url.URL
	caDir          string
	combinedCAPath string
	proxyCAPath    string
	hasSystemCA    bool
	cleanupOnce    sync.Once
}

// prepareCredentialProxy mints a sandbox-lifetime client JWT from warp-server,
// fetches and SHA-256-pins the self-hosted proxy's CA certificate against the
// server-authorized ca_fingerprints, and writes CA trust files for the task.
func prepareCredentialProxy(ctx context.Context, cfg credentialProxyConfig) (*credentialProxySetup, error) {
	if cfg.UpstreamProxyURL == nil {
		return nil, errors.New("credential proxy URL is required")
	}
	serverRootURL := strings.TrimRight(strings.TrimSpace(cfg.ServerRootURL), "/")
	if serverRootURL == "" {
		return nil, errors.New("server root URL is required for credential proxy")
	}
	if strings.TrimSpace(cfg.ExecutionAPIKey) == "" {
		return nil, errors.New("execution API key is required for credential proxy")
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: credentialProxyRequestTimeout,
			Transport: &http.Transport{
				Proxy:                 nil,
				DialContext:           (&net.Dialer{Timeout: credentialProxyDialTimeout}).DialContext,
				TLSHandshakeTimeout:   credentialProxyRequestTimeout,
				ResponseHeaderTimeout: credentialProxyRequestTimeout,
			},
		}
	}

	tokenResp, err := mintClientTokenWithRetry(ctx, httpClient, serverRootURL, cfg.ExecutionAPIKey, cfg.InitialRetryWait, cfg.RetryTimeout)
	if err != nil {
		return nil, err
	}
	if tokenResp.Token == "" || tokenResp.ExpiresAt.IsZero() {
		return nil, errors.New("credential proxy client-token response missing token or expires_at")
	}
	fingerprints := normalizeFingerprints(tokenResp.CAFingerprints)
	if len(fingerprints) == 0 {
		return nil, errors.New("credential proxy client-token response missing ca_fingerprints")
	}

	caPEM, pinnedFP, err := fetchAndPinProxyCA(ctx, httpClient, cfg.UpstreamProxyURL, fingerprints)
	if err != nil {
		return nil, err
	}

	caDir, err := os.MkdirTemp("", "oz-credential-proxy-*")
	if err != nil {
		return nil, fmt.Errorf("create credential proxy CA dir: %w", err)
	}
	if err := os.Chmod(caDir, 0o700); err != nil {
		_ = os.RemoveAll(caDir)
		return nil, fmt.Errorf("chmod credential proxy CA dir: %w", err)
	}

	systemCAPEM := cfg.SystemCABundlePEM
	if len(systemCAPEM) == 0 {
		systemCAPEM = loadSystemCABundlePEM()
	}

	proxyCAPath := filepath.Join(caDir, "proxy-ca.pem")
	if err := os.WriteFile(proxyCAPath, caPEM, 0o600); err != nil {
		_ = os.RemoveAll(caDir)
		return nil, fmt.Errorf("write proxy CA file: %w", err)
	}

	combinedCAPath := filepath.Join(caDir, "combined-ca.pem")
	var combined bytes.Buffer
	if len(systemCAPEM) > 0 {
		combined.Write(systemCAPEM)
		if !bytes.HasSuffix(systemCAPEM, []byte("\n")) {
			combined.WriteByte('\n')
		}
	}
	combined.Write(caPEM)
	if err := os.WriteFile(combinedCAPath, combined.Bytes(), 0o600); err != nil {
		_ = os.RemoveAll(caDir)
		return nil, fmt.Errorf("write combined CA bundle: %w", err)
	}

	authProxyURL := *cfg.UpstreamProxyURL
	authProxyURL.User = url.UserPassword(credentialProxyBasicUsername, tokenResp.Token)

	return &credentialProxySetup{
		Token:             tokenResp.Token,
		ProxyURLWithAuth:  authProxyURL.String(),
		PinnedFingerprint: pinnedFP,
		upstreamURL:       cfg.UpstreamProxyURL,
		caDir:             caDir,
		combinedCAPath:    combinedCAPath,
		proxyCAPath:       proxyCAPath,
		hasSystemCA:       len(systemCAPEM) > 0,
	}, nil
}

// EnvVars returns the proxy and CA trust environment variables for the task,
// merging NO_PROXY with existing entries and excluding Warp control-plane hosts.
func (s *credentialProxySetup) EnvVars(existingEnv []string, serverRootURL, sessionSharingURL string) []string {
	noProxy := buildCredentialProxyNoProxy(existingEnv, serverRootURL, sessionSharingURL, s.upstreamURL.String())

	vars := []string{
		"HTTP_PROXY=" + s.ProxyURLWithAuth,
		"HTTPS_PROXY=" + s.ProxyURLWithAuth,
		"http_proxy=" + s.ProxyURLWithAuth,
		"https_proxy=" + s.ProxyURLWithAuth,
		"NO_PROXY=" + noProxy,
		"no_proxy=" + noProxy,
		"NODE_EXTRA_CA_CERTS=" + s.proxyCAPath,
	}
	if s.hasSystemCA {
		vars = append(vars,
			"SSL_CERT_FILE="+s.combinedCAPath,
			"CURL_CA_BUNDLE="+s.combinedCAPath,
			"REQUESTS_CA_BUNDLE="+s.combinedCAPath,
			"GIT_SSL_CAINFO="+s.combinedCAPath,
			"AWS_CA_BUNDLE="+s.combinedCAPath,
		)
	}
	return vars
}

func (s *credentialProxySetup) Cleanup() {
	s.cleanupOnce.Do(func() {
		_ = os.RemoveAll(s.caDir)
	})
}

// mintClientTokenWithRetry calls POST /internal/credential-proxy/client-token.
// Because the worker starts executing immediately after sending task_claimed
// while warp-server commits ClaimExecution and RequireSelfHostedCredentialProxy,
// transient 401/503 responses are retried briefly until the claim settles.
func mintClientTokenWithRetry(
	ctx context.Context,
	httpClient *http.Client,
	serverRootURL, apiKey string,
	initialWait, retryTimeout time.Duration,
) (credentialProxyClientTokenResponse, error) {
	if initialWait <= 0 {
		initialWait = credentialProxyInitialRetryWait
	}
	if retryTimeout <= 0 {
		retryTimeout = credentialProxyRetryTimeout
	}
	deadline := time.Now().Add(retryTimeout)
	wait := initialWait

	for {
		parsed, status, err := mintClientToken(ctx, httpClient, serverRootURL, apiKey)
		if err == nil && status == http.StatusOK {
			return parsed, nil
		}
		retryable := err == nil && (status == http.StatusUnauthorized || status == http.StatusServiceUnavailable)
		if !retryable || !time.Now().Before(deadline) {
			if err != nil {
				return credentialProxyClientTokenResponse{}, err
			}
			return credentialProxyClientTokenResponse{}, fmt.Errorf("credential proxy client-token returned HTTP %d", status)
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return credentialProxyClientTokenResponse{}, ctx.Err()
		case <-timer.C:
		}
		wait = min(wait*2, credentialProxyMaxRetryWait)
	}
}

func mintClientToken(ctx context.Context, httpClient *http.Client, serverRootURL, apiKey string) (credentialProxyClientTokenResponse, int, error) {
	endpoint := serverRootURL + credentialProxyClientTokenPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, http.NoBody)
	if err != nil {
		return credentialProxyClientTokenResponse{}, 0, fmt.Errorf("build client-token request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := httpClient.Do(req) // #nosec G107 -- URL is validated worker ServerRootURL with fixed path.
	if err != nil {
		return credentialProxyClientTokenResponse{}, 0, fmt.Errorf("request client-token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return credentialProxyClientTokenResponse{}, resp.StatusCode, nil
	}
	var parsed credentialProxyClientTokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, credentialProxyMaxResponseBytes)).Decode(&parsed); err != nil {
		return credentialProxyClientTokenResponse{}, resp.StatusCode, fmt.Errorf("decode client-token response: %w", err)
	}
	return parsed, resp.StatusCode, nil
}

func fetchAndPinProxyCA(ctx context.Context, httpClient *http.Client, upstreamURL *url.URL, allowedFingerprints []string) ([]byte, string, error) {
	endpoint := upstreamURL.String() + credentialProxyCAPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, "", fmt.Errorf("build CA fetch request: %w", err)
	}
	resp, err := httpClient.Do(req) // #nosec G107 -- URL is validated operator credential_proxy_url with fixed path.
	if err != nil {
		return nil, "", fmt.Errorf("fetch credential proxy CA: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("credential proxy CA endpoint returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, credentialProxyMaxResponseBytes))
	if err != nil {
		return nil, "", fmt.Errorf("read credential proxy CA: %w", err)
	}
	block, _ := pem.Decode(body)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, "", errors.New("credential proxy CA response is not a valid PEM certificate")
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return nil, "", fmt.Errorf("parse credential proxy CA certificate: %w", err)
	}
	sum := sha256.Sum256(block.Bytes)
	fp := hex.EncodeToString(sum[:])
	if !slices.Contains(allowedFingerprints, fp) {
		return nil, "", fmt.Errorf("credential proxy CA fingerprint %s does not match server-authorized ca_fingerprints", fp)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes}), fp, nil
}

func normalizeFingerprints(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, fp := range raw {
		trimmed := strings.ToLower(strings.TrimSpace(fp))
		if len(trimmed) == sha256.Size*2 {
			if _, err := hex.DecodeString(trimmed); err == nil && !slices.Contains(out, trimmed) {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func loadSystemCABundlePEM() []byte {
	var candidates []string
	if envPath := strings.TrimSpace(os.Getenv("SSL_CERT_FILE")); envPath != "" {
		candidates = append(candidates, envPath)
	}
	candidates = append(candidates, defaultSystemCABundlePaths...)
	for _, path := range candidates {
		data, err := os.ReadFile(path) // #nosec G304 -- fixed OS CA bundle paths or explicit SSL_CERT_FILE.
		if err == nil && len(bytes.TrimSpace(data)) > 0 {
			return data
		}
	}
	return nil
}

func buildCredentialProxyNoProxy(existingEnv []string, urls ...string) string {
	var entries []string
	add := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part != "" && !slices.Contains(entries, part) {
				entries = append(entries, part)
			}
		}
	}

	for _, entry := range existingEnv {
		key, val, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(key, "NO_PROXY") {
			add(val)
		}
	}
	if hostVal := os.Getenv("NO_PROXY"); hostVal != "" {
		add(hostVal)
	}
	if hostVal := os.Getenv("no_proxy"); hostVal != "" {
		add(hostVal)
	}

	add("localhost,127.0.0.1,::1,host.docker.internal")
	for _, rawURL := range urls {
		if rawURL == "" {
			continue
		}
		if parsed, err := url.Parse(rawURL); err == nil && parsed.Hostname() != "" {
			add(parsed.Hostname())
		}
	}
	return strings.Join(entries, ",")
}
