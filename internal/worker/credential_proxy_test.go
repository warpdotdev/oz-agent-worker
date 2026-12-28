package worker

import (
	"bufio"
	"bytes"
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
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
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

func newTestCredentialProxySetup(t *testing.T) *credentialProxySetup {
	t.Helper()
	_, _, caPEM, caFP := generateTestCA(t, "test-proxy-ca")
	upstreamURL, err := ValidateCredentialProxyURL("http://proxy.internal:3128")
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	return &credentialProxySetup{
		Token:             "jwt-secret-token",
		ProxyURLWithAuth:  "http://warp:jwt-secret-token@proxy.internal:3128",
		UpstreamURL:       upstreamURL,
		CAPEM:             caPEM,
		PinnedFingerprint: caFP,
		NoProxy:           "localhost,127.0.0.1,::1,host.docker.internal,app.warp.dev,proxy.internal",
	}
}

func envSliceToMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			out[k] = v
		}
	}
	return out
}

func assertCredentialProxyEnv(t *testing.T, envMap map[string]string, setup *credentialProxySetup, wantProxyCA, wantCombinedCA string, wantCAPEM bool) {
	t.Helper()
	want := map[string]string{
		"HTTP_PROXY":          setup.ProxyURLWithAuth,
		"HTTPS_PROXY":         setup.ProxyURLWithAuth,
		"http_proxy":          setup.ProxyURLWithAuth,
		"https_proxy":         setup.ProxyURLWithAuth,
		"NO_PROXY":            setup.NoProxy,
		"no_proxy":            setup.NoProxy,
		"SSL_CERT_FILE":       wantCombinedCA,
		"CURL_CA_BUNDLE":      wantCombinedCA,
		"REQUESTS_CA_BUNDLE":  wantCombinedCA,
		"GIT_SSL_CAINFO":      wantCombinedCA,
		"AWS_CA_BUNDLE":       wantCombinedCA,
		"NODE_EXTRA_CA_CERTS": wantProxyCA,
	}
	for k, w := range want {
		if got := envMap[k]; got != w {
			t.Errorf("env[%q] = %q, want %q", k, got, w)
		}
	}
	gotPEM, hasPEM := envMap[credentialProxyCACertEnv]
	if wantCAPEM {
		if !hasPEM || gotPEM != string(setup.CAPEM) {
			t.Errorf("env[%q] present=%v, match=%v, want PEM", credentialProxyCACertEnv, hasPEM, gotPEM == string(setup.CAPEM))
		}
	} else if hasPEM {
		t.Errorf("unexpected %s in env", credentialProxyCACertEnv)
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

func TestValidateCredentialProxyURLForBackend(t *testing.T) {
	loopbackURLs := []string{
		"http://127.0.0.1:3128",
		"http://127.0.1.1:3128",
		"http://localhost:3128",
		"https://LOCALHOST.:8443",
		"http://sub.localhost:3128",
		"http://[::1]:3128",
	}
	for _, backend := range []string{"", "docker", "kubernetes"} {
		for _, raw := range loopbackURLs {
			if _, err := ValidateCredentialProxyURLForBackend(raw, backend); err == nil {
				t.Errorf("ValidateCredentialProxyURLForBackend(%q, %q) = nil, want loopback error", raw, backend)
			}
		}
		for _, raw := range []string{"http://proxy.internal:3128", "http://host.docker.internal:3128", "https://10.0.0.5:8443"} {
			if _, err := ValidateCredentialProxyURLForBackend(raw, backend); err != nil {
				t.Errorf("ValidateCredentialProxyURLForBackend(%q, %q) unexpected error: %v", raw, backend, err)
			}
		}
	}
	for _, backend := range []string{"direct", "command"} {
		for _, raw := range loopbackURLs {
			if _, err := ValidateCredentialProxyURLForBackend(raw, backend); err != nil {
				t.Errorf("ValidateCredentialProxyURLForBackend(%q, %q) unexpected error: %v", raw, backend, err)
			}
		}
	}
}

func TestValidateCredentialProxyEnvConflicts(t *testing.T) {
	for _, entry := range []string{
		"HTTP_PROXY=http://other:8080",
		"http_proxy=http://other:8080",
		"HTTPS_PROXY=http://other:8080",
		"https_proxy=http://other:8080",
		"NO_PROXY=example.com",
		"no_proxy=example.com",
		"SSL_CERT_FILE=/etc/custom.pem",
		"CURL_CA_BUNDLE=/etc/custom.pem",
		"REQUESTS_CA_BUNDLE=/etc/custom.pem",
		"GIT_SSL_CAINFO=/etc/custom.pem",
		"AWS_CA_BUNDLE=/etc/custom.pem",
		"NODE_EXTRA_CA_CERTS=/etc/custom.pem",
		"WARP_CREDENTIAL_PROXY_CA_CERT=custom",
	} {
		if err := validateCredentialProxyEnvConflicts([]string{entry}); err == nil {
			t.Errorf("validateCredentialProxyEnvConflicts(%q) = nil, want error", entry)
		}
	}
	if err := validateCredentialProxyEnvConflicts([]string{"BUILD_MODE=debug", "CUSTOM_VAR=1"}); err != nil {
		t.Errorf("validateCredentialProxyEnvConflicts unexpected error: %v", err)
	}
}

func TestWorkerNew_CredentialProxyURL(t *testing.T) {
	t.Run("accepts non-direct backend without warning or clearing", func(t *testing.T) {
		w, err := New(context.Background(), Config{
			APIKey:             "test-key",
			WorkerID:           "test-worker",
			BackendType:        "command",
			CredentialProxyURL: "http://proxy.internal:3128",
			Command:            &CommandBackendConfig{DispatchCommand: "true"},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if w.credentialProxyURL == nil || w.credentialProxyURL.String() != "http://proxy.internal:3128" {
			t.Fatalf("credentialProxyURL = %v, want http://proxy.internal:3128", w.credentialProxyURL)
		}
	})

	t.Run("rejects loopback on docker and kubernetes", func(t *testing.T) {
		for _, backend := range []string{"", "docker", "kubernetes"} {
			_, err := New(context.Background(), Config{
				APIKey:             "test-key",
				WorkerID:           "test-worker",
				BackendType:        backend,
				CredentialProxyURL: "http://127.0.0.1:3128",
			})
			if err == nil || !strings.Contains(err.Error(), "loopback") {
				t.Errorf("New(backend=%q) err = %v, want loopback error", backend, err)
			}
		}
	})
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
		ServerRootURL:    warpServer.URL,
		UpstreamProxyURL: upstreamURL,
		ExecutionAPIKey:  "wk-exec-secret-key",
		InitialRetryWait: 5 * time.Millisecond,
		RetryTimeout:     time.Second,
	})
	if err != nil {
		t.Fatalf("prepareCredentialProxy: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("client-token attempts = %d, want 2", attempts.Load())
	}
	if setup.PinnedFingerprint != caFP {
		t.Fatalf("PinnedFingerprint = %q, want %q", setup.PinnedFingerprint, caFP)
	}
	if !bytes.Equal(setup.CAPEM, caPEM) {
		t.Fatal("CAPEM does not match fetched CA")
	}

	caFiles, err := setup.WriteHostCAFiles(sysPEM)
	if err != nil {
		t.Fatalf("WriteHostCAFiles: %v", err)
	}
	caDir := caFiles.dir
	defer caFiles.Cleanup()

	// Standard Go HTTP client using ProxyURLWithAuth + combined-ca.pem connects directly
	// to warp-credential-proxy with Basic auth and validates the MITM leaf cert.
	combinedBytes, err := os.ReadFile(caFiles.CombinedCAPath)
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

	caFiles.Cleanup()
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
	_, err := prepareCredentialProxy(context.Background(), credentialProxyConfig{
		ServerRootURL:    warpServer.URL,
		UpstreamProxyURL: upstreamURL,
		ExecutionAPIKey:  "wk-exec-key",
		InitialRetryWait: 5 * time.Millisecond,
		RetryTimeout:     50 * time.Millisecond,
	})
	if err == nil {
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

func TestDirectBackend_CredentialProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires Unix /bin/sh")
	}
	setup := newTestCredentialProxySetup(t)
	envDumpPath := filepath.Join(t.TempDir(), "env.txt")
	fakeOz := filepath.Join(t.TempDir(), "fake-oz")
	script := "#!/bin/sh\nenv > " + shellSingleQuote(envDumpPath) + "\n" +
		"test -r \"$NODE_EXTRA_CA_CERTS\" && test -r \"$SSL_CERT_FILE\"\n"
	if err := os.WriteFile(fakeOz, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake oz: %v", err)
	}

	b, err := NewDirectBackend(context.Background(), DirectBackendConfig{
		WorkspaceRoot: t.TempDir(),
		OzPath:        fakeOz,
		Env:           map[string]string{"CUSTOM_OP": "ok"},
	})
	if err != nil {
		t.Fatalf("NewDirectBackend: %v", err)
	}

	res := b.ExecuteTask(context.Background(), &TaskParams{
		TaskID:          "task-direct-proxy",
		BaseArgs:        []string{"agent", "run"},
		EnvVars:         []string{"TASK_VAR=1"},
		CredentialProxy: setup,
	})
	if res.Error != nil {
		t.Fatalf("ExecuteTask failed: %v", res.Error)
	}

	raw, err := os.ReadFile(envDumpPath)
	if err != nil {
		t.Fatalf("read env dump: %v", err)
	}
	envMap := envSliceToMap(strings.Split(strings.TrimSpace(string(raw)), "\n"))
	proxyCAPath := envMap["NODE_EXTRA_CA_CERTS"]
	combinedCAPath := envMap["SSL_CERT_FILE"]
	if proxyCAPath == "" || combinedCAPath == "" {
		t.Fatalf("missing CA paths in env: NODE_EXTRA_CA_CERTS=%q SSL_CERT_FILE=%q", proxyCAPath, combinedCAPath)
	}
	assertCredentialProxyEnv(t, envMap, setup, proxyCAPath, combinedCAPath, false)

	// Temp CA files must be cleaned up after ExecuteTask returns.
	if _, err := os.Stat(filepath.Dir(proxyCAPath)); !os.IsNotExist(err) {
		t.Fatalf("expected temp CA dir %s to be removed, stat err=%v", filepath.Dir(proxyCAPath), err)
	}

	t.Run("operator env override fails proxied task", func(t *testing.T) {
		bConflict, err := NewDirectBackend(context.Background(), DirectBackendConfig{
			WorkspaceRoot: t.TempDir(),
			OzPath:        fakeOz,
			Env:           map[string]string{"https_proxy": "http://override:8080"},
		})
		if err != nil {
			t.Fatalf("NewDirectBackend: %v", err)
		}
		res := bConflict.ExecuteTask(context.Background(), &TaskParams{
			TaskID:          "task-direct-conflict",
			BaseArgs:        []string{"agent", "run"},
			CredentialProxy: setup,
		})
		if res.Error == nil || !strings.Contains(res.Error.Error(), "cannot override credential proxy variable HTTPS_PROXY") {
			t.Fatalf("err = %v, want override error", res.Error)
		}
	})

	t.Run("setup script env override fails proxied task", func(t *testing.T) {
		bSetupConflict, err := NewDirectBackend(context.Background(), DirectBackendConfig{
			WorkspaceRoot: t.TempDir(),
			OzPath:        fakeOz,
			SetupCommand:  `printf '%s\n' 'SSL_CERT_FILE=/tmp/bad.pem' >> "$OZ_ENVIRONMENT_FILE"`,
		})
		if err != nil {
			t.Fatalf("NewDirectBackend: %v", err)
		}
		res := bSetupConflict.ExecuteTask(context.Background(), &TaskParams{
			TaskID:          "task-direct-setup-conflict",
			BaseArgs:        []string{"agent", "run"},
			CredentialProxy: setup,
		})
		if res.Error == nil || !strings.Contains(res.Error.Error(), "cannot override credential proxy variable SSL_CERT_FILE") {
			t.Fatalf("err = %v, want setup override error", res.Error)
		}
	})

	t.Run("non-proxied task allows operator proxy env", func(t *testing.T) {
		plainOz := filepath.Join(t.TempDir(), "plain-oz")
		if err := os.WriteFile(plainOz, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatalf("write plain oz: %v", err)
		}
		bPlain, err := NewDirectBackend(context.Background(), DirectBackendConfig{
			WorkspaceRoot: t.TempDir(),
			OzPath:        plainOz,
			Env:           map[string]string{"HTTPS_PROXY": "http://corp:8080"},
		})
		if err != nil {
			t.Fatalf("NewDirectBackend: %v", err)
		}
		res := bPlain.ExecuteTask(context.Background(), &TaskParams{
			TaskID:   "task-direct-plain",
			BaseArgs: []string{"agent", "run"},
		})
		if res.Error != nil {
			t.Fatalf("non-proxied ExecuteTask failed: %v", res.Error)
		}
	})
}

func TestDockerBackend_CredentialProxy(t *testing.T) {
	setup := newTestCredentialProxySetup(t)
	baseArgs := []string{"agent", "run", "--task-id", "task-1"}

	t.Run("proxied task wraps entrypoint and sets all env vars", func(t *testing.T) {
		cmd, env := dockerContainerCommandAndEnv(&TaskParams{
			TaskID:          "task-1",
			BaseArgs:        baseArgs,
			EnvVars:         []string{"TASK_VAR=1"},
			CredentialProxy: setup,
		}, map[string]string{"OPERATOR_VAR": "2"})

		if len(cmd) != 4+len(baseArgs) || cmd[0] != "/bin/sh" || cmd[1] != "-c" || cmd[3] != "oz-task" {
			t.Fatalf("unexpected wrapped cmd: %#v", cmd)
		}
		if !reflect.DeepEqual(cmd[4:], baseArgs) {
			t.Fatalf("wrapped args = %#v, want %#v", cmd[4:], baseArgs)
		}
		if !strings.Contains(cmd[2], credentialProxyContainerCASetupScript()) || !strings.Contains(cmd[2], `exec /agent/entrypoint.sh "$@"`) {
			t.Fatalf("wrapper script missing shared CA setup or exec: %s", cmd[2])
		}
		envMap := envSliceToMap(env)
		assertCredentialProxyEnv(t, envMap, setup, credentialProxyContainerCAPath, credentialProxyContainerCombinedCAPath, true)
		if envMap["OPERATOR_VAR"] != "2" || envMap["TASK_VAR"] != "1" {
			t.Fatalf("expected operator and task vars preserved: %v", envMap)
		}
	})

	t.Run("non-proxied task keeps original command and env", func(t *testing.T) {
		cmd, env := dockerContainerCommandAndEnv(&TaskParams{
			TaskID:   "task-1",
			BaseArgs: baseArgs,
			EnvVars:  []string{"TASK_VAR=1"},
		}, map[string]string{"HTTPS_PROXY": "http://corp:8080"})

		wantCmd := append([]string{"/agent/entrypoint.sh"}, baseArgs...)
		if !reflect.DeepEqual(cmd, wantCmd) {
			t.Fatalf("non-proxied cmd = %#v, want %#v", cmd, wantCmd)
		}
		envMap := envSliceToMap(env)
		if _, has := envMap[credentialProxyCACertEnv]; has {
			t.Fatalf("non-proxied task should not receive %s", credentialProxyCACertEnv)
		}
		if envMap["HTTPS_PROXY"] != "http://corp:8080" {
			t.Fatalf("non-proxied task operator HTTPS_PROXY = %q, want http://corp:8080", envMap["HTTPS_PROXY"])
		}
	})

	t.Run("operator env override fails proxied task before docker call", func(t *testing.T) {
		b := &DockerBackend{
			config: DockerBackendConfig{
				WorkerID: "w1",
				Env:      map[string]string{"CURL_CA_BUNDLE": "/custom/ca.pem"},
			},
		}
		res := b.ExecuteTask(context.Background(), &TaskParams{
			TaskID:          "task-docker-conflict",
			BaseArgs:        baseArgs,
			CredentialProxy: setup,
		})
		if res.Error == nil || !strings.Contains(res.Error.Error(), "cannot override credential proxy variable CURL_CA_BUNDLE") {
			t.Fatalf("err = %v, want override error", res.Error)
		}
	})
}

func TestKubernetesBackend_CredentialProxy(t *testing.T) {
	setup := newTestCredentialProxySetup(t)
	baseArgs := []string{"agent", "run", "--task-id", "task-k8s"}

	captureCreatedJob := func(t *testing.T, cfg KubernetesBackendConfig, params *TaskParams) (*batchv1.Job, ExecuteResult) {
		t.Helper()
		cs := fake.NewClientset()
		var created *batchv1.Job
		cs.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
			job := action.(k8stesting.CreateAction).GetObject().(*batchv1.Job).DeepCopy()
			created = job
			return true, nil, context.Canceled
		})
		cfg.Namespace = "default"
		cfg.WorkerID = "test-worker"
		b := &KubernetesBackend{
			config:    cfg,
			clientset: cs,
		}
		res := b.ExecuteTask(context.Background(), params)
		return created, res
	}

	t.Run("proxied task injects proxy env and snippet into task container only, not setup container", func(t *testing.T) {
		job, _ := captureCreatedJob(t, KubernetesBackendConfig{
			SetupCommand: "echo setup",
			TaskEnv:      map[string]string{"CUSTOM_OP": "ok"},
		}, &TaskParams{
			TaskID:          "task-k8s-proxy",
			ExecutionID:     "exec-1",
			DockerImage:     "ubuntu:24.04",
			BaseArgs:        baseArgs,
			EnvVars:         []string{"TASK_VAR=1"},
			CredentialProxy: setup,
		})
		if job == nil {
			t.Fatal("expected Job to be created")
		}

		var setupContainer *corev1.Container
		for i := range job.Spec.Template.Spec.InitContainers {
			if job.Spec.Template.Spec.InitContainers[i].Name == kubernetesSetupContainerName {
				setupContainer = &job.Spec.Template.Spec.InitContainers[i]
			}
		}
		if setupContainer == nil {
			t.Fatal("expected setup init container")
		}
		for _, env := range setupContainer.Env {
			if _, reserved := credentialProxyReservedEnvVars[strings.ToUpper(env.Name)]; reserved {
				t.Errorf("setup container must not receive credential proxy env var %q", env.Name)
			}
		}

		var taskContainer *corev1.Container
		for i := range job.Spec.Template.Spec.Containers {
			if job.Spec.Template.Spec.Containers[i].Name == kubernetesTaskContainerName {
				taskContainer = &job.Spec.Template.Spec.Containers[i]
			}
		}
		if taskContainer == nil {
			t.Fatal("expected task container")
		}
		if len(taskContainer.Command) != 4 || taskContainer.Command[0] != "/bin/sh" || taskContainer.Command[1] != "-c" || taskContainer.Command[3] != "oz-task" {
			t.Fatalf("unexpected task container command: %#v", taskContainer.Command)
		}
		if !reflect.DeepEqual(taskContainer.Args, baseArgs) {
			t.Fatalf("task container args = %#v, want %#v", taskContainer.Args, baseArgs)
		}
		if !strings.Contains(taskContainer.Command[2], credentialProxyContainerCASetupScript()) {
			t.Fatalf("task wrapper script missing shared CA setup snippet: %s", taskContainer.Command[2])
		}
		if !strings.Contains(taskContainer.Command[2], "readonly 'HTTPS_PROXY'") {
			t.Fatalf("task wrapper script missing readonly guard for proxy env vars: %s", taskContainer.Command[2])
		}
		envMap := make(map[string]string, len(taskContainer.Env))
		for _, e := range taskContainer.Env {
			envMap[e.Name] = e.Value
		}
		assertCredentialProxyEnv(t, envMap, setup, credentialProxyContainerCAPath, credentialProxyContainerCombinedCAPath, true)
	})

	t.Run("non-proxied task keeps original wrapper script and env", func(t *testing.T) {
		job, _ := captureCreatedJob(t, KubernetesBackendConfig{
			SetupCommand: "echo setup",
			TaskEnv:      map[string]string{"HTTPS_PROXY": "http://corp:8080"},
		}, &TaskParams{
			TaskID:      "task-k8s-plain",
			ExecutionID: "exec-2",
			DockerImage: "ubuntu:24.04",
			BaseArgs:    baseArgs,
		})
		if job == nil {
			t.Fatal("expected Job to be created")
		}
		taskContainer := job.Spec.Template.Spec.Containers[0]
		if taskContainer.Command[2] != kubernetesTaskWrapperScript(nil, false) {
			t.Fatalf("non-proxied wrapper script changed:\ngot:\n%s\nwant:\n%s", taskContainer.Command[2], kubernetesTaskWrapperScript(nil, false))
		}
		for _, e := range taskContainer.Env {
			if e.Name == credentialProxyCACertEnv || e.Name == "NODE_EXTRA_CA_CERTS" {
				t.Errorf("non-proxied task container should not receive %q", e.Name)
			}
		}
	})

	t.Run("operator TaskEnv override fails proxied task", func(t *testing.T) {
		job, res := captureCreatedJob(t, KubernetesBackendConfig{
			TaskEnv: map[string]string{"AWS_CA_BUNDLE": "/custom/ca.pem"},
		}, &TaskParams{
			TaskID:          "task-k8s-conflict-env",
			ExecutionID:     "exec-3",
			DockerImage:     "ubuntu:24.04",
			BaseArgs:        baseArgs,
			CredentialProxy: setup,
		})
		if job != nil {
			t.Fatal("expected Job creation to be skipped on env conflict")
		}
		if res.Error == nil || !strings.Contains(res.Error.Error(), "cannot override credential proxy variable AWS_CA_BUNDLE") {
			t.Fatalf("err = %v, want override error", res.Error)
		}
	})

	t.Run("pod template task container env override fails proxied task", func(t *testing.T) {
		job, res := captureCreatedJob(t, KubernetesBackendConfig{
			PodTemplate: &corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: kubernetesTaskContainerName,
					Env:  []corev1.EnvVar{{Name: "no_proxy", Value: "custom.local"}},
				}},
			},
		}, &TaskParams{
			TaskID:          "task-k8s-conflict-tpl",
			ExecutionID:     "exec-4",
			DockerImage:     "ubuntu:24.04",
			BaseArgs:        baseArgs,
			CredentialProxy: setup,
		})
		if job != nil {
			t.Fatal("expected Job creation to be skipped on pod_template env conflict")
		}
		if res.Error == nil || !strings.Contains(res.Error.Error(), "cannot override credential proxy variable NO_PROXY") {
			t.Fatalf("err = %v, want override error", res.Error)
		}
	})
}

func TestCommandBackend_CredentialProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires Unix /bin/sh")
	}
	setup := newTestCredentialProxySetup(t)
	payloadFile := filepath.Join(t.TempDir(), "payload.json")
	subprocEnvFile := filepath.Join(t.TempDir(), "subproc-env.txt")

	b, err := NewCommandBackend(context.Background(), CommandBackendConfig{
		DispatchCommand: "cat > " + shellSingleQuote(payloadFile) + " && env > " + shellSingleQuote(subprocEnvFile),
		ServerRootURL:   "https://app.warp.dev",
		WorkerID:        "cmd-worker",
	})
	if err != nil {
		t.Fatalf("NewCommandBackend: %v", err)
	}

	res := b.ExecuteTask(context.Background(), &TaskParams{
		TaskID:          "task-cmd-proxy",
		ExecutionID:     "exec-cmd-1",
		DockerImage:     "ubuntu:24.04",
		BaseArgs:        []string{"agent", "run"},
		EnvVars:         []string{"TASK_VAR=1"},
		CredentialProxy: setup,
	})
	if res.Error != nil || res.Outcome != ExecuteOutcomeSpawned {
		t.Fatalf("ExecuteTask = %+v, want spawned without error", res)
	}

	var payload DispatchPayload
	rawPayload, err := os.ReadFile(payloadFile)
	if err != nil {
		t.Fatalf("read payload: %v", err)
	}
	if err := json.Unmarshal(rawPayload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	assertCredentialProxyEnv(t, payload.Env, setup, credentialProxyContainerCAPath, credentialProxyContainerCombinedCAPath, true)

	// Dispatch subprocess environment must not contain the proxy token or CA PEM.
	rawSubprocEnv, err := os.ReadFile(subprocEnvFile)
	if err != nil {
		t.Fatalf("read subproc env: %v", err)
	}
	if strings.Contains(string(rawSubprocEnv), setup.Token) || strings.Contains(string(rawSubprocEnv), credentialProxyCACertEnv+"=") {
		t.Fatal("dispatch subprocess environment leaked credential proxy variables")
	}

	t.Run("non-proxied payload has no credential proxy vars", func(t *testing.T) {
		p := NewDispatchPayload(&TaskParams{
			TaskID:  "task-cmd-plain",
			EnvVars: []string{"TASK_VAR=1"},
		}, "https://app.warp.dev", "cmd-worker")
		if _, has := p.Env[credentialProxyCACertEnv]; has {
			t.Fatalf("non-proxied payload should not contain %s", credentialProxyCACertEnv)
		}
		if _, has := p.Env["HTTPS_PROXY"]; has {
			t.Fatal("non-proxied payload should not contain HTTPS_PROXY")
		}
	})
}

func TestCredentialProxyContainerCASetupScript_RealShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX /bin/sh snippet test requires Unix")
	}
	_, _, proxyPEM, _ := generateTestCA(t, "snippet-proxy-ca")
	_, _, imageSysPEM, _ := generateTestCA(t, "snippet-image-sys-ca")
	_, _, sidecarSysPEM, _ := generateTestCA(t, "snippet-sidecar-sys-ca")

	runSnippet := func(t *testing.T, script string, env []string, args ...string) (string, string, error) {
		t.Helper()
		cmdArgs := append([]string{"-c", script, "oz-task"}, args...)
		cmd := exec.Command("/bin/sh", cmdArgs...)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}

	t.Run("with image system bundle and argument forwarding", func(t *testing.T) {
		dir := t.TempDir()
		imageBundle := filepath.Join(dir, "system-ca.crt")
		// Intentionally omit trailing newline to verify newline separator handling.
		if err := os.WriteFile(imageBundle, bytes.TrimRight(imageSysPEM, "\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sidecarBundle := filepath.Join(dir, "sidecar-ca.crt")
		if err := os.WriteFile(sidecarBundle, sidecarSysPEM, 0o644); err != nil {
			t.Fatal(err)
		}
		stubEntrypoint := filepath.Join(dir, "entrypoint.sh")
		if err := os.WriteFile(stubEntrypoint, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		caDir := filepath.Join(dir, "out")
		proxyPath := filepath.Join(caDir, "proxy-ca.pem")
		combinedPath := filepath.Join(caDir, "combined-ca.pem")
		script := buildCredentialProxyCASetupScript(caDir, proxyPath, combinedPath, []string{imageBundle, sidecarBundle}) +
			"\nexec " + shellSingleQuote(stubEntrypoint) + ` "$@"`

		stdout, stderr, err := runSnippet(t, script, []string{credentialProxyCACertEnv + "=" + string(proxyPEM)}, "agent", "run", "--prompt", "hello world")
		if err != nil {
			t.Fatalf("snippet failed: %v\nstderr: %s", err, stderr)
		}
		if stdout != "agent\nrun\n--prompt\nhello world\n" {
			t.Fatalf("forwarded args stdout = %q", stdout)
		}

		dirInfo, err := os.Stat(caDir)
		if err != nil || dirInfo.Mode().Perm() != 0o755 {
			t.Fatalf("caDir mode = %v (err=%v), want 0755", dirInfo.Mode().Perm(), err)
		}
		for _, p := range []string{proxyPath, combinedPath} {
			info, err := os.Stat(p)
			if err != nil || info.Mode().Perm() != 0o644 {
				t.Fatalf("%s mode = %v (err=%v), want 0644", p, info.Mode().Perm(), err)
			}
		}

		gotProxy, err := os.ReadFile(proxyPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(gotProxy, bytes.TrimSpace(proxyPEM)) {
			t.Fatal("proxy-ca.pem does not contain proxy CA")
		}

		gotCombined, err := os.ReadFile(combinedPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(gotCombined, bytes.TrimSpace(imageSysPEM)) || !bytes.Contains(gotCombined, bytes.TrimSpace(proxyPEM)) {
			t.Fatal("combined-ca.pem missing image system CA or proxy CA")
		}
		if bytes.Contains(gotCombined, bytes.TrimSpace(sidecarSysPEM)) {
			t.Fatal("combined-ca.pem should prefer image system CA over sidecar fallback")
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(gotCombined) {
			t.Fatal("combined-ca.pem is not valid PEM")
		}
	})

	t.Run("without image system bundle falls back to sidecar bundle", func(t *testing.T) {
		dir := t.TempDir()
		missingImageBundle := filepath.Join(dir, "missing-system-ca.crt")
		sidecarBundle := filepath.Join(dir, "sidecar-ca.crt")
		if err := os.WriteFile(sidecarBundle, sidecarSysPEM, 0o644); err != nil {
			t.Fatal(err)
		}
		caDir := filepath.Join(dir, "out")
		proxyPath := filepath.Join(caDir, "proxy-ca.pem")
		combinedPath := filepath.Join(caDir, "combined-ca.pem")
		script := buildCredentialProxyCASetupScript(caDir, proxyPath, combinedPath, []string{missingImageBundle, sidecarBundle})

		_, stderr, err := runSnippet(t, script, []string{credentialProxyCACertEnv + "=" + string(proxyPEM)})
		if err != nil {
			t.Fatalf("snippet failed: %v\nstderr: %s", err, stderr)
		}
		gotCombined, err := os.ReadFile(combinedPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(gotCombined, bytes.TrimSpace(sidecarSysPEM)) || !bytes.Contains(gotCombined, bytes.TrimSpace(proxyPEM)) {
			t.Fatal("combined-ca.pem missing sidecar fallback CA or proxy CA")
		}
	})

	t.Run("without any system bundle exits with clear error", func(t *testing.T) {
		dir := t.TempDir()
		caDir := filepath.Join(dir, "out")
		script := buildCredentialProxyCASetupScript(
			caDir,
			filepath.Join(caDir, "proxy-ca.pem"),
			filepath.Join(caDir, "combined-ca.pem"),
			[]string{filepath.Join(dir, "missing-1"), filepath.Join(dir, "missing-2")},
		)
		_, stderr, err := runSnippet(t, script, []string{credentialProxyCACertEnv + "=" + string(proxyPEM)})
		if err == nil {
			t.Fatal("expected error when no system CA bundle exists")
		}
		if !strings.Contains(stderr, "no system CA bundle found") {
			t.Fatalf("stderr = %q, want clear error about missing system CA bundle", stderr)
		}
	})

	t.Run("unwritable path exits with clear error", func(t *testing.T) {
		dir := t.TempDir()
		blockerFile := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(blockerFile, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		caDir := filepath.Join(blockerFile, "sub")
		script := buildCredentialProxyCASetupScript(
			caDir,
			filepath.Join(caDir, "proxy-ca.pem"),
			filepath.Join(caDir, "combined-ca.pem"),
			[]string{filepath.Join(dir, "unused")},
		)
		_, stderr, err := runSnippet(t, script, []string{credentialProxyCACertEnv + "=" + string(proxyPEM)})
		if err == nil {
			t.Fatal("expected error for unwritable path")
		}
		if !strings.Contains(stderr, "failed to prepare credential proxy CA directory") {
			t.Fatalf("stderr = %q, want clear directory preparation error", stderr)
		}
	})

	t.Run("missing WARP_CREDENTIAL_PROXY_CA_CERT exits with clear error", func(t *testing.T) {
		dir := t.TempDir()
		caDir := filepath.Join(dir, "out")
		script := buildCredentialProxyCASetupScript(
			caDir,
			filepath.Join(caDir, "proxy-ca.pem"),
			filepath.Join(caDir, "combined-ca.pem"),
			[]string{filepath.Join(dir, "unused")},
		)
		_, stderr, err := runSnippet(t, script, nil)
		if err == nil {
			t.Fatal("expected error when WARP_CREDENTIAL_PROXY_CA_CERT is unset")
		}
		if !strings.Contains(stderr, credentialProxyCACertEnv+" is not set") {
			t.Fatalf("stderr = %q, want missing env error", stderr)
		}
	})
}
