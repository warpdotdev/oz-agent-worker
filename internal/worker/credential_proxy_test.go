package worker

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func generateTestCA(t *testing.T, cn string) (cert *x509.Certificate, key *ecdsa.PrivateKey, certPEM []byte, fingerprint string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	sum := sha256.Sum256(der)
	return parsed, priv, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), hex.EncodeToString(sum[:])
}

func generateLeafTLSConfig(t *testing.T, caCert *x509.Certificate, caKey *ecdsa.PrivateKey, host string) *tls.Config {
	t.Helper()
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{host},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  leafKey,
		}},
	}
}

func TestValidateCredentialProxyURL(t *testing.T) {
	tests := []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{raw: "", want: ""},
		{raw: "http://127.0.0.1:3128", want: "http://127.0.0.1:3128"},
		{raw: "http://127.0.0.1:3128/", want: "http://127.0.0.1:3128"},
		{raw: "https://proxy.internal:8443", want: "https://proxy.internal:8443"},
		{raw: "ftp://127.0.0.1:3128", wantErr: true},
		{raw: "http://", wantErr: true},
		{raw: "http://user:pass@127.0.0.1:3128", wantErr: true},
		{raw: "http://127.0.0.1:3128/subpath", wantErr: true},
		{raw: "http://127.0.0.1:3128?foo=bar", wantErr: true},
		{raw: "http://127.0.0.1:3128#frag", wantErr: true},
	}

	for _, tc := range tests {
		got, err := ValidateCredentialProxyURL(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ValidateCredentialProxyURL(%q) = %v, want error", tc.raw, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ValidateCredentialProxyURL(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		gotStr := ""
		if got != nil {
			gotStr = got.String()
		}
		if gotStr != tc.want {
			t.Errorf("ValidateCredentialProxyURL(%q) = %q, want %q", tc.raw, gotStr, tc.want)
		}
	}
}

func TestCredentialProxyBridge_ConnectForwardsJWTAndRefreshes(t *testing.T) {
	caCert, caKey, caPEM, caFP := generateTestCA(t, "test-proxy-ca")
	sysCert, _, sysPEM, _ := generateTestCA(t, "test-system-root")
	_ = sysCert

	var (
		mu             sync.Mutex
		nowTime        = time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
		tokenSeq       int
		seenProxyAuths []string
	)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return nowTime
	}

	// Fake warp-server serving /internal/credential-proxy/client-token.
	warpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != credentialProxyClientTokenPath {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer wk-exec-secret-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		tokenSeq++
		tok := "jwt-token-" + string(rune('0'+tokenSeq))
		exp := nowTime.Add(60 * time.Second)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(credentialProxyClientTokenResponse{
			Token:          tok,
			ExpiresAt:      exp,
			CAFingerprints: []string{caFP},
		})
	}))
	defer warpServer.Close()

	// Fake warp-credential-proxy serving /_internal/ca and MITM'ing CONNECT for allowed.example:443.
	upstreamProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == credentialProxyCAPath {
			w.Header().Set("Content-Type", "application/x-pem-file")
			_, _ = w.Write(caPEM)
			return
		}
		if r.Method != http.MethodConnect {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		auth := r.Header.Get("Proxy-Authorization")
		if !strings.HasPrefix(auth, "Bearer jwt-token-") {
			http.Error(w, "proxy auth required", http.StatusProxyAuthRequired)
			return
		}
		mu.Lock()
		seenProxyAuths = append(seenProxyAuths, auth)
		mu.Unlock()

		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		tlsConn := tls.Server(conn, generateLeafTLSConfig(t, caCert, caKey, "allowed.example"))
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		defer func() { _ = tlsConn.Close() }()
		req, err := http.ReadRequest(bufio.NewReader(tlsConn))
		if err != nil {
			return
		}
		_ = req.Body.Close()
		_, _ = io.WriteString(tlsConn, "HTTP/1.1 200 OK\r\nContent-Length: 14\r\nConnection: close\r\n\r\ninjected-value")
	}))
	defer upstreamProxy.Close()

	upstreamURL, err := ValidateCredentialProxyURL(upstreamProxy.URL)
	if err != nil {
		t.Fatalf("parse upstream proxy URL: %v", err)
	}

	bridge, err := startCredentialProxyBridge(context.Background(), credentialProxyBridgeConfig{
		ServerRootURL:     warpServer.URL,
		UpstreamProxyURL:  upstreamURL,
		ExecutionAPIKey:   "wk-exec-secret-key",
		SystemCABundlePEM: sysPEM,
		Now:               getNow,
	})
	if err != nil {
		t.Fatalf("startCredentialProxyBridge: %v", err)
	}
	defer bridge.Close()

	// Verify combined CA bundle includes both system root and pinned proxy CA.
	combinedBytes, err := os.ReadFile(bridge.combinedCAPath)
	if err != nil {
		t.Fatalf("read combined CA bundle: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(combinedBytes) {
		t.Fatal("failed to load combined CA bundle")
	}

	bridgeURL, err := url.Parse(bridge.ProxyURL())
	if err != nil {
		t.Fatalf("parse bridge URL: %v", err)
	}
	doRequest := func() string {
		t.Helper()
		client := &http.Client{
			Transport: &http.Transport{
				Proxy:             http.ProxyURL(bridgeURL),
				TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
				DisableKeepAlives: true,
			},
		}
		resp, err := client.Get("https://allowed.example/bearer")
		if err != nil {
			t.Fatalf("proxied HTTPS GET failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, body = %s", resp.StatusCode, string(body))
		}
		return string(body)
	}

	if got := doRequest(); got != "injected-value" {
		t.Fatalf("first response = %q, want %q", got, "injected-value")
	}
	// Advance clock past refresh leeway (60s - 15s = 45s) and verify a fresh JWT is minted.
	mu.Lock()
	nowTime = nowTime.Add(50 * time.Second)
	mu.Unlock()
	if got := doRequest(); got != "injected-value" {
		t.Fatalf("second response = %q, want %q", got, "injected-value")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenProxyAuths) != 2 || seenProxyAuths[0] != "Bearer jwt-token-1" || seenProxyAuths[1] != "Bearer jwt-token-2" {
		t.Fatalf("seen Proxy-Authorization headers = %v, want [Bearer jwt-token-1, Bearer jwt-token-2]", seenProxyAuths)
	}
}

func TestCredentialProxyBridge_RejectsMismatchedCAFingerprint(t *testing.T) {
	_, _, wrongCAPEM, _ := generateTestCA(t, "rogue-proxy-ca")
	_, _, _, expectedFP := generateTestCA(t, "real-proxy-ca")

	warpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(credentialProxyClientTokenResponse{
			Token:          "jwt-token-1",
			ExpiresAt:      time.Now().Add(time.Minute),
			CAFingerprints: []string{expectedFP},
		})
	}))
	defer warpServer.Close()

	var connectCalls atomic.Int32
	upstreamProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == credentialProxyCAPath {
			_, _ = w.Write(wrongCAPEM)
			return
		}
		connectCalls.Add(1)
		http.Error(w, "should never be reached", http.StatusTeapot)
	}))
	defer upstreamProxy.Close()

	upstreamURL, _ := ValidateCredentialProxyURL(upstreamProxy.URL)
	bridge, err := startCredentialProxyBridge(context.Background(), credentialProxyBridgeConfig{
		ServerRootURL:    warpServer.URL,
		UpstreamProxyURL: upstreamURL,
		ExecutionAPIKey:  "wk-exec-key",
		WatchInterval:    20 * time.Millisecond,
		WatchTimeout:     60 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("startCredentialProxyBridge: %v", err)
	}
	defer bridge.Close()

	// Proxy CA file must remain empty because the rogue CA failed fingerprint pinning.
	proxyCABytes, err := os.ReadFile(bridge.proxyCAPath)
	if err != nil {
		t.Fatalf("read proxy CA path: %v", err)
	}
	if len(proxyCABytes) != 0 {
		t.Fatalf("expected unpinned rogue CA not to be written, got %d bytes", len(proxyCABytes))
	}

	// CONNECT must fail closed without dialing upstream proxy.
	conn, err := net.Dial("tcp", bridge.listener.Addr().String())
	if err != nil {
		t.Fatalf("dial bridge: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("CONNECT status = %d, want 502", resp.StatusCode)
	}
	if connectCalls.Load() != 0 {
		t.Fatalf("upstream proxy received %d CONNECT calls despite CA mismatch, want 0", connectCalls.Load())
	}
}

func TestCredentialProxyBridge_DelayedActivationAndNonProxiedPassthrough(t *testing.T) {
	_, _, caPEM, caFP := generateTestCA(t, "delayed-proxy-ca")

	var ready atomic.Bool
	warpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ready.Load() {
			http.Error(w, "not proxy-required yet", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(credentialProxyClientTokenResponse{
			Token:          "jwt-after-get-task-secrets",
			ExpiresAt:      time.Now().Add(time.Minute),
			CAFingerprints: []string{caFP},
		})
	}))
	defer warpServer.Close()

	// Plain target server for verifying non-proxied direct tunneling when client-token returns 403.
	directTarget, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen direct target: %v", err)
	}
	defer func() { _ = directTarget.Close() }()
	go func() {
		conn, err := directTarget.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, "direct-ok")
	}()

	upstreamProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == credentialProxyCAPath {
			_, _ = w.Write(caPEM)
			return
		}
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer upstreamProxy.Close()

	upstreamURL, _ := ValidateCredentialProxyURL(upstreamProxy.URL)
	bridge, err := startCredentialProxyBridge(context.Background(), credentialProxyBridgeConfig{
		ServerRootURL:    warpServer.URL,
		UpstreamProxyURL: upstreamURL,
		ExecutionAPIKey:  "wk-exec-key",
		WatchInterval:    20 * time.Millisecond,
		WatchTimeout:     2 * time.Second,
	})
	if err != nil {
		t.Fatalf("startCredentialProxyBridge: %v", err)
	}
	defer bridge.Close()

	// While server returns 403 (non-proxied execution), CONNECT tunnels directly.
	conn, err := net.Dial("tcp", bridge.listener.Addr().String())
	if err != nil {
		t.Fatalf("dial bridge: %v", err)
	}
	_, _ = io.WriteString(conn, "CONNECT "+directTarget.Addr().String()+" HTTP/1.1\r\nHost: "+directTarget.Addr().String()+"\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read direct CONNECT response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("direct CONNECT status = %d, want 200", resp.StatusCode)
	}
	data, _ := io.ReadAll(br)
	_ = conn.Close()
	if string(data) != "direct-ok" {
		t.Fatalf("direct tunnel body = %q, want %q", string(data), "direct-ok")
	}

	// Simulate GetTaskSecrets enabling credential proxy for the execution; background watcher should pin the CA.
	ready.Store(true)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		got, err := os.ReadFile(bridge.proxyCAPath)
		if err == nil && len(got) > 0 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for background watcher to pin proxy CA after activation")
}

func TestBuildCredentialProxyNoProxy(t *testing.T) {
	t.Setenv("NO_PROXY", "corp.internal")
	t.Setenv("no_proxy", "")
	got := buildCredentialProxyNoProxy(
		[]string{"NO_PROXY=existing.local,127.0.0.1"},
		"https://staging.warp.dev",
		"ws://session.internal:8081",
		"http://proxy.internal:3128",
	)
	for _, want := range []string{"existing.local", "corp.internal", "localhost", "127.0.0.1", "::1", "staging.warp.dev", "session.internal", "proxy.internal"} {
		if !strings.Contains(","+got+",", ","+want+",") {
			t.Errorf("NO_PROXY = %q, missing %q", got, want)
		}
	}
}
