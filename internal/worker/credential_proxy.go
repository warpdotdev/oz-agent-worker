package worker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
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

	"github.com/warpdotdev/oz-agent-worker/internal/log"
)

const (
	credentialProxyClientTokenPath = "/internal/credential-proxy/client-token" // #nosec G101 -- URL path, not a credential.
	credentialProxyCAPath          = "/_internal/ca"

	credentialProxyRequestTimeout      = 10 * time.Second
	credentialProxyDialTimeout         = 15 * time.Second
	credentialProxyRefreshLeeway       = 15 * time.Second
	credentialProxyWatchInterval       = 250 * time.Millisecond
	credentialProxyWatchTimeout        = 30 * time.Second
	credentialProxyMaxResponseBytes    = 64 * 1024
	credentialProxyShutdownGracePeriod = 2 * time.Second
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

type credentialProxyBridgeConfig struct {
	ServerRootURL     string
	UpstreamProxyURL  *url.URL
	ExecutionAPIKey   string
	SystemCABundlePEM []byte
	HTTPClient        *http.Client
	WatchInterval     time.Duration
	WatchTimeout      time.Duration
	Now               func() time.Time
}

type credentialProxyClientTokenResponse struct {
	Token          string    `json:"token"`
	ExpiresAt      time.Time `json:"expires_at"`
	CAFingerprints []string  `json:"ca_fingerprints"`
}

// credentialProxyBridge runs a per-execution loopback HTTP/CONNECT proxy that
// injects automatically refreshed Warp credential-proxy client JWTs and keeps
// the task's pinned proxy CA bundle up to date.
type credentialProxyBridge struct {
	serverRootURL string
	upstreamURL   *url.URL
	apiKey        string
	httpClient    *http.Client
	directHTTP    *http.Transport
	now           func() time.Time

	listener       net.Listener
	server         *http.Server
	caDir          string
	combinedCAPath string
	proxyCAPath    string
	systemCAPEM    []byte

	refreshMu sync.Mutex

	mu                sync.Mutex
	token             string
	tokenExpiresAt    time.Time
	fingerprints      []string
	pinnedFingerprint string
	activated         bool

	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

func startCredentialProxyBridge(parentCtx context.Context, cfg credentialProxyBridgeConfig) (*credentialProxyBridge, error) {
	if cfg.UpstreamProxyURL == nil {
		return nil, errors.New("credential proxy URL is required")
	}
	if strings.TrimSpace(cfg.ServerRootURL) == "" {
		return nil, errors.New("server root URL is required for credential proxy")
	}
	if strings.TrimSpace(cfg.ExecutionAPIKey) == "" {
		return nil, errors.New("execution API key is required for credential proxy")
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

	combinedCAPath := filepath.Join(caDir, "combined-ca.pem")
	proxyCAPath := filepath.Join(caDir, "proxy-ca.pem")
	if err := writeFileAtomic(combinedCAPath, systemCAPEM); err != nil {
		_ = os.RemoveAll(caDir)
		return nil, fmt.Errorf("write initial CA bundle: %w", err)
	}
	if err := writeFileAtomic(proxyCAPath, nil); err != nil {
		_ = os.RemoveAll(caDir)
		return nil, fmt.Errorf("write initial proxy CA file: %w", err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(caDir)
		return nil, fmt.Errorf("listen on loopback for credential proxy bridge: %w", err)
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
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	watchInterval := cfg.WatchInterval
	if watchInterval <= 0 {
		watchInterval = credentialProxyWatchInterval
	}
	watchTimeout := cfg.WatchTimeout
	if watchTimeout <= 0 {
		watchTimeout = credentialProxyWatchTimeout
	}

	bridgeCtx, cancel := context.WithCancel(parentCtx)
	bridge := &credentialProxyBridge{
		serverRootURL:  strings.TrimRight(cfg.ServerRootURL, "/"),
		upstreamURL:    cfg.UpstreamProxyURL,
		apiKey:         cfg.ExecutionAPIKey,
		httpClient:     httpClient,
		directHTTP:     &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: credentialProxyDialTimeout}).DialContext},
		now:            nowFn,
		listener:       listener,
		caDir:          caDir,
		combinedCAPath: combinedCAPath,
		proxyCAPath:    proxyCAPath,
		systemCAPEM:    append([]byte(nil), systemCAPEM...),
		cancel:         cancel,
	}
	bridge.server = &http.Server{
		Handler:           bridge,
		ReadHeaderTimeout: 30 * time.Second,
	}

	bridge.wg.Add(1)
	go func() {
		defer bridge.wg.Done()
		if err := bridge.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Warnf(bridgeCtx, "Credential proxy loopback bridge stopped unexpectedly: %v", err)
		}
	}()

	// Attempt an upfront token + CA pin so executions already marked as requiring
	// the proxy have the pinned CA on disk before the agent process starts.
	initCtx, initCancel := context.WithTimeout(bridgeCtx, credentialProxyRequestTimeout)
	_, proxied, initErr := bridge.ensureTokenAndCA(initCtx)
	initCancel()
	if initErr != nil {
		log.Warnf(bridgeCtx, "Initial credential proxy client-token check failed: %v", initErr)
	}
	if !proxied {
		// On self-hosted executions, warp-server sets credential_proxy_required
		// when the agent calls GetTaskSecrets shortly after startup. Poll briefly
		// so the pinned CA is on disk before the first tool command runs.
		bridge.wg.Add(1)
		go bridge.watchForActivation(bridgeCtx, watchInterval, watchTimeout)
	}

	return bridge, nil
}

func (b *credentialProxyBridge) watchForActivation(ctx context.Context, interval, timeout time.Duration) {
	defer b.wg.Done()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-ticker.C:
			reqCtx, cancel := context.WithTimeout(ctx, credentialProxyRequestTimeout)
			_, proxied, err := b.ensureTokenAndCA(reqCtx)
			cancel()
			if err == nil && proxied {
				log.Infof(ctx, "Activated self-hosted credential proxy bridge and pinned CA certificate")
				return
			}
		}
	}
}

func (b *credentialProxyBridge) ProxyURL() string {
	return "http://" + b.listener.Addr().String()
}

// EnvVars returns the proxy and CA trust environment variables for the task,
// merging NO_PROXY with existing entries and excluding Warp control-plane hosts.
func (b *credentialProxyBridge) EnvVars(existingEnv []string, serverRootURL, sessionSharingURL string) []string {
	proxyURL := b.ProxyURL()
	noProxy := buildCredentialProxyNoProxy(existingEnv, serverRootURL, sessionSharingURL, b.upstreamURL.String())

	vars := []string{
		"HTTP_PROXY=" + proxyURL,
		"HTTPS_PROXY=" + proxyURL,
		"http_proxy=" + proxyURL,
		"https_proxy=" + proxyURL,
		"NO_PROXY=" + noProxy,
		"no_proxy=" + noProxy,
		"NODE_EXTRA_CA_CERTS=" + b.proxyCAPath,
	}
	// Only override system-replacing CA bundle vars when we have a combined bundle
	// containing system roots (otherwise public HTTPS hosts would fail verification).
	if len(b.systemCAPEM) > 0 {
		vars = append(vars,
			"SSL_CERT_FILE="+b.combinedCAPath,
			"CURL_CA_BUNDLE="+b.combinedCAPath,
			"REQUESTS_CA_BUNDLE="+b.combinedCAPath,
			"GIT_SSL_CAINFO="+b.combinedCAPath,
			"AWS_CA_BUNDLE="+b.combinedCAPath,
		)
	}
	return vars
}

func (b *credentialProxyBridge) Close() {
	b.closeOnce.Do(func() {
		b.cancel()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), credentialProxyShutdownGracePeriod)
		_ = b.server.Shutdown(shutdownCtx)
		cancel()
		b.directHTTP.CloseIdleConnections()
		b.wg.Wait()
		_ = os.RemoveAll(b.caDir)
	})
}

func (b *credentialProxyBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		b.handleConnect(w, r)
		return
	}
	b.handleHTTP(w, r)
}

func (b *credentialProxyBridge) ensureTokenAndCA(ctx context.Context) (string, bool, error) {
	now := b.now()
	b.mu.Lock()
	if b.token != "" &&
		now.Add(credentialProxyRefreshLeeway).Before(b.tokenExpiresAt) &&
		b.pinnedFingerprint != "" &&
		slices.Contains(b.fingerprints, b.pinnedFingerprint) {
		tok := b.token
		b.mu.Unlock()
		return tok, true, nil
	}
	b.mu.Unlock()

	b.refreshMu.Lock()
	defer b.refreshMu.Unlock()

	// Re-check under refreshMu in case another goroutine already refreshed.
	now = b.now()
	b.mu.Lock()
	if b.token != "" &&
		now.Add(credentialProxyRefreshLeeway).Before(b.tokenExpiresAt) &&
		b.pinnedFingerprint != "" &&
		slices.Contains(b.fingerprints, b.pinnedFingerprint) {
		tok := b.token
		b.mu.Unlock()
		return tok, true, nil
	}
	wasActivated := b.activated
	currentPinned := b.pinnedFingerprint
	b.mu.Unlock()

	resp, status, err := b.mintClientToken(ctx)
	if err != nil {
		return "", wasActivated, err
	}
	if status == http.StatusForbidden || status == http.StatusNotFound {
		if wasActivated {
			return "", true, fmt.Errorf("credential proxy client-token rejected with HTTP %d after activation", status)
		}
		return "", false, nil
	}
	if status != http.StatusOK {
		return "", wasActivated, fmt.Errorf("credential proxy client-token returned HTTP %d", status)
	}
	if resp.Token == "" || resp.ExpiresAt.IsZero() {
		return "", true, errors.New("credential proxy client-token response missing token or expires_at")
	}
	fingerprints := normalizeFingerprints(resp.CAFingerprints)
	if len(fingerprints) == 0 {
		return "", true, errors.New("credential proxy client-token response missing ca_fingerprints")
	}

	pinned := currentPinned
	if pinned == "" || !slices.Contains(fingerprints, pinned) {
		caPEM, fp, err := b.fetchAndPinCA(ctx, fingerprints)
		if err != nil {
			return "", true, err
		}
		if err := b.writePinnedCABundles(caPEM); err != nil {
			return "", true, err
		}
		pinned = fp
	}

	b.mu.Lock()
	b.token = resp.Token
	b.tokenExpiresAt = resp.ExpiresAt
	b.fingerprints = fingerprints
	b.pinnedFingerprint = pinned
	b.activated = true
	b.mu.Unlock()

	return resp.Token, true, nil
}

func (b *credentialProxyBridge) mintClientToken(ctx context.Context) (credentialProxyClientTokenResponse, int, error) {
	endpoint := b.serverRootURL + credentialProxyClientTokenPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, http.NoBody)
	if err != nil {
		return credentialProxyClientTokenResponse{}, 0, fmt.Errorf("build client-token request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+b.apiKey)

	resp, err := b.httpClient.Do(req) // #nosec G107 -- URL is validated worker ServerRootURL with fixed path.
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

func (b *credentialProxyBridge) fetchAndPinCA(ctx context.Context, allowedFingerprints []string) ([]byte, string, error) {
	endpoint := b.upstreamURL.String() + credentialProxyCAPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, "", fmt.Errorf("build CA fetch request: %w", err)
	}
	resp, err := b.httpClient.Do(req) // #nosec G107 -- URL is validated operator credential_proxy_url with fixed path.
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
	canonicalPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes})
	return canonicalPEM, fp, nil
}

func (b *credentialProxyBridge) writePinnedCABundles(proxyCAPEM []byte) error {
	if err := writeFileAtomic(b.proxyCAPath, proxyCAPEM); err != nil {
		return fmt.Errorf("write proxy CA file: %w", err)
	}
	var combined bytes.Buffer
	if len(b.systemCAPEM) > 0 {
		combined.Write(b.systemCAPEM)
		if !bytes.HasSuffix(b.systemCAPEM, []byte("\n")) {
			combined.WriteByte('\n')
		}
	}
	combined.Write(proxyCAPEM)
	if err := writeFileAtomic(b.combinedCAPath, combined.Bytes()); err != nil {
		return fmt.Errorf("write combined CA bundle: %w", err)
	}
	return nil
}

func (b *credentialProxyBridge) handleConnect(w http.ResponseWriter, r *http.Request) {
	if r.Host == "" || strings.ContainsAny(r.Host, "\r\n \t") {
		http.Error(w, "invalid CONNECT authority", http.StatusBadRequest)
		return
	}
	token, proxied, err := b.ensureTokenAndCA(r.Context())
	if err != nil {
		log.Warnf(r.Context(), "Credential proxy CONNECT preparation failed: %v", err)
		http.Error(w, "credential proxy unavailable", http.StatusBadGateway)
		return
	}

	var (
		upstreamConn net.Conn
		upstreamBuf  *bufio.Reader
	)
	if !proxied {
		upstreamConn, err = (&net.Dialer{Timeout: credentialProxyDialTimeout}).DialContext(r.Context(), "tcp", r.Host)
		if err != nil {
			http.Error(w, "upstream dial failed", http.StatusBadGateway)
			return
		}
	} else {
		upstreamConn, err = b.dialUpstreamProxy(r.Context())
		if err != nil {
			log.Warnf(r.Context(), "Failed to dial credential proxy: %v", err)
			http.Error(w, "credential proxy unreachable", http.StatusBadGateway)
			return
		}
		connectReq := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Bearer %s\r\n\r\n", r.Host, r.Host, token)
		if _, err := io.WriteString(upstreamConn, connectReq); err != nil {
			_ = upstreamConn.Close()
			http.Error(w, "credential proxy handshake failed", http.StatusBadGateway)
			return
		}
		upstreamBuf = bufio.NewReader(upstreamConn)
		resp, err := http.ReadResponse(upstreamBuf, &http.Request{Method: http.MethodConnect})
		if err != nil {
			_ = upstreamConn.Close()
			http.Error(w, "credential proxy handshake failed", http.StatusBadGateway)
			return
		}
		if resp.StatusCode != http.StatusOK {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			_ = upstreamConn.Close()
			http.Error(w, strings.TrimSpace(string(errBody)), resp.StatusCode)
			return
		}
		_ = resp.Body.Close()
	}

	clientConn, clientRW, err := http.NewResponseController(w).Hijack()
	if err != nil {
		_ = upstreamConn.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = clientConn.Close()
		_ = upstreamConn.Close()
		return
	}

	var clientReader io.Reader = clientConn
	if clientRW != nil && clientRW.Reader.Buffered() > 0 {
		clientReader = clientRW.Reader
	}
	var upstreamReader io.Reader = upstreamConn
	if upstreamBuf != nil && upstreamBuf.Buffered() > 0 {
		upstreamReader = upstreamBuf
	}
	relayBidirectional(clientConn, clientReader, upstreamConn, upstreamReader)
}

func (b *credentialProxyBridge) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL == nil || !r.URL.IsAbs() {
		http.Error(w, "proxy requires absolute request URL", http.StatusBadRequest)
		return
	}
	token, proxied, err := b.ensureTokenAndCA(r.Context())
	if err != nil {
		log.Warnf(r.Context(), "Credential proxy HTTP preparation failed: %v", err)
		http.Error(w, "credential proxy unavailable", http.StatusBadGateway)
		return
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	outReq.Header.Del("Proxy-Connection")
	outReq.Header.Del("Proxy-Authorization")

	var resp *http.Response
	if proxied {
		outReq.Header.Set("Proxy-Authorization", "Bearer "+token)
		transport := &http.Transport{
			Proxy:                 http.ProxyURL(b.upstreamURL),
			DialContext:           (&net.Dialer{Timeout: credentialProxyDialTimeout}).DialContext,
			DisableKeepAlives:     true,
			TLSHandshakeTimeout:   credentialProxyRequestTimeout,
			ResponseHeaderTimeout: credentialProxyRequestTimeout,
		}
		defer transport.CloseIdleConnections()
		resp, err = transport.RoundTrip(outReq)
	} else {
		resp, err = b.directHTTP.RoundTrip(outReq)
	}
	if err != nil {
		http.Error(w, "proxy request failed", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (b *credentialProxyBridge) dialUpstreamProxy(ctx context.Context) (net.Conn, error) {
	host := b.upstreamURL.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		if b.upstreamURL.Scheme == "https" {
			host = net.JoinHostPort(host, "443")
		} else {
			host = net.JoinHostPort(host, "80")
		}
	}
	dialer := &net.Dialer{Timeout: credentialProxyDialTimeout}
	if b.upstreamURL.Scheme == "https" {
		tlsDialer := &tls.Dialer{
			NetDialer: dialer,
			Config:    &tls.Config{ServerName: b.upstreamURL.Hostname(), MinVersion: tls.VersionTLS12},
		}
		return tlsDialer.DialContext(ctx, "tcp", host)
	}
	return dialer.DialContext(ctx, "tcp", host)
}

func relayBidirectional(a net.Conn, aReader io.Reader, b net.Conn, bReader io.Reader) {
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, aReader)
		closeWrite(b)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, bReader)
		closeWrite(a)
	}()
	wg.Wait()
}

func closeWrite(conn net.Conn) {
	type halfCloser interface {
		CloseWrite() error
	}
	if hc, ok := conn.(halfCloser); ok {
		_ = hc.CloseWrite()
	}
}

func copyResponseHeaders(dst, src http.Header) {
	for k, values := range src {
		if strings.EqualFold(k, "Proxy-Connection") || strings.EqualFold(k, "Proxy-Authenticate") {
			continue
		}
		for _, v := range values {
			dst.Add(k, v)
		}
	}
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

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".ca-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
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
