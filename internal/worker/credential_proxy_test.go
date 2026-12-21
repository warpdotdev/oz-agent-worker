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
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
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

func TestPrepareCredentialProxy_MintsSandboxJWTAndPinsCA(t *testing.T) {
	caCert, caKey, caPEM, caFP := generateTestCA(t, "test-proxy-ca")
	_, _, sysPEM, _ := generateTestCA(t, "test-system-root")

	// Return 401 on the first attempt to exercise the claim-commit retry path.
	var attempts atomic.Int32
	warpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != credentialProxyClientTokenPath {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer wk-exec-secret-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if attempts.Add(1) == 1 {
			http.Error(w, "claim still committing", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(credentialProxyClientTokenResponse{
			Token:          "eyJhbGciOiJSUzI1NiJ9.sandbox-lifetime.sig",
			ExpiresAt:      time.Now().Add(24 * time.Hour),
			CAFingerprints: []string{caFP},
		})
	}))
	defer warpServer.Close()

	// Fake warp-credential-proxy accepting Basic auth (password = JWT) on CONNECT.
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
		encoded := strings.TrimPrefix(r.Header.Get("Proxy-Authorization"), "Basic ")
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || string(decoded) != "warp:eyJhbGciOiJSUzI1NiJ9.sandbox-lifetime.sig" {
			http.Error(w, "proxy auth required", http.StatusProxyAuthRequired)
			return
		}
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

	setup, err := prepareCredentialProxy(context.Background(), credentialProxyConfig{
		ServerRootURL:     warpServer.URL,
		UpstreamProxyURL:  upstreamURL,
		ExecutionAPIKey:   "wk-exec-secret-key",
		SystemCABundlePEM: sysPEM,
		InitialRetryWait:  5 * time.Millisecond,
		RetryTimeout:      time.Second,
	})
	if err != nil {
		t.Fatalf("prepareCredentialProxy: %v", err)
	}
	caDir := setup.caDir
	defer setup.Cleanup()

	if attempts.Load() != 2 {
		t.Fatalf("client-token attempts = %d, want 2", attempts.Load())
	}
	if setup.PinnedFingerprint != caFP {
		t.Fatalf("PinnedFingerprint = %q, want %q", setup.PinnedFingerprint, caFP)
	}

	// Standard Go HTTP client using ProxyURLWithAuth + combined-ca.pem connects directly
	// to warp-credential-proxy with Basic auth and validates the MITM leaf cert.
	combinedBytes, err := os.ReadFile(setup.combinedCAPath)
	if err != nil {
		t.Fatalf("read combined CA bundle: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(combinedBytes) {
		t.Fatal("failed to load combined CA bundle")
	}
	proxyURL, err := url.Parse(setup.ProxyURLWithAuth)
	if err != nil {
		t.Fatalf("parse ProxyURLWithAuth: %v", err)
	}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
	}
	resp, err := client.Get("https://allowed.example/bearer")
	if err != nil {
		t.Fatalf("direct proxied HTTPS GET failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "injected-value" {
		t.Fatalf("status=%d body=%q, want 200 injected-value", resp.StatusCode, string(body))
	}

	setup.Cleanup()
	if _, err := os.Stat(caDir); !os.IsNotExist(err) {
		t.Fatalf("expected CA dir %s to be removed on Cleanup, stat err=%v", caDir, err)
	}
}

func TestPrepareCredentialProxy_RejectsMismatchedCAFingerprint(t *testing.T) {
	_, _, wrongCAPEM, _ := generateTestCA(t, "rogue-proxy-ca")
	_, _, _, expectedFP := generateTestCA(t, "real-proxy-ca")

	warpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(credentialProxyClientTokenResponse{
			Token:          "jwt-token-1",
			ExpiresAt:      time.Now().Add(time.Hour),
			CAFingerprints: []string{expectedFP},
		})
	}))
	defer warpServer.Close()

	upstreamProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == credentialProxyCAPath {
			_, _ = w.Write(wrongCAPEM)
			return
		}
		http.NotFound(w, r)
	}))
	defer upstreamProxy.Close()

	upstreamURL, _ := ValidateCredentialProxyURL(upstreamProxy.URL)
	setup, err := prepareCredentialProxy(context.Background(), credentialProxyConfig{
		ServerRootURL:    warpServer.URL,
		UpstreamProxyURL: upstreamURL,
		ExecutionAPIKey:  "wk-exec-key",
		InitialRetryWait: 5 * time.Millisecond,
		RetryTimeout:     50 * time.Millisecond,
	})
	if err == nil {
		setup.Cleanup()
		t.Fatal("expected CA fingerprint mismatch error, got nil")
	}
	if !strings.Contains(err.Error(), "does not match server-authorized ca_fingerprints") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPrepareCredentialProxy_FailsOnMissingFingerprints(t *testing.T) {
	warpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(credentialProxyClientTokenResponse{
			Token:     "jwt-token-1",
			ExpiresAt: time.Now().Add(time.Hour),
		})
	}))
	defer warpServer.Close()

	upstreamURL, _ := ValidateCredentialProxyURL("http://127.0.0.1:3128")
	_, err := prepareCredentialProxy(context.Background(), credentialProxyConfig{
		ServerRootURL:    warpServer.URL,
		UpstreamProxyURL: upstreamURL,
		ExecutionAPIKey:  "wk-exec-key",
	})
	if err == nil || !strings.Contains(err.Error(), "missing ca_fingerprints") {
		t.Fatalf("err = %v, want missing ca_fingerprints", err)
	}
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
