package credentialproxy

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testProxyToken = "wcp_synthetic"
	testSession    = "agv_synthetic"
	testJWT        = "synthetic-warp-identity-token"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func testCA(t *testing.T) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test execution CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: cert}, cert
}

type fakeVault struct {
	mu      sync.Mutex
	value   string
	token   string
	logins  int
	server  *httptest.Server
	kvPaths map[string]bool
}

func newFakeVault(t *testing.T, value string) *fakeVault {
	t.Helper()
	v := &fakeVault{value: value, kvPaths: map[string]bool{"/v1/secret/data/github": true, "/v1/kv1/github": false}}
	v.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		defer v.mu.Unlock()
		if r.Header.Get("X-Vault-Namespace") != "admin" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/v1/auth/jwt/login" {
			var body struct{ Role, JWT string }
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Role != "oz-agent" || body.JWT != testJWT {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			v.logins++
			v.token = "vault-token-" + string(rune('a'+v.logins))
			_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": v.token, "lease_duration": 600}})
			return
		}
		kv2, ok := v.kvPaths[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("X-Vault-Token") != v.token {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		data := map[string]any{"token": v.value}
		if kv2 {
			data = map[string]any{"data": data, "metadata": map[string]any{"version": 1}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(v.server.Close)
	return v
}

func (v *fakeVault) set(fn func(v *fakeVault)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	fn(v)
}

func (v *fakeVault) loginCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.logins
}

type upstreamRequest struct {
	path, authorization string
}

type proxyTest struct {
	proxy     *Proxy
	server    *httptest.Server
	upstream  *httptest.Server
	other     *httptest.Server
	plain     *httptest.Server
	vault     *fakeVault
	log       *syncBuffer
	roots     *x509.CertPool
	caSubject string
	seen      chan upstreamRequest
}

func newProxyTest(t *testing.T) *proxyTest {
	t.Helper()
	pt := &proxyTest{seen: make(chan upstreamRequest, 16), log: &syncBuffer{}}
	record := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pt.seen <- upstreamRequest{path: r.URL.Path, authorization: r.Header.Get("Authorization")}
		_, _ = io.WriteString(w, "ok")
	})
	pt.upstream = httptest.NewTLSServer(record)
	t.Cleanup(pt.upstream.Close)
	pt.other = httptest.NewTLSServer(record)
	t.Cleanup(pt.other.Close)
	pt.plain = httptest.NewServer(record)
	t.Cleanup(pt.plain.Close)
	pt.vault = newFakeVault(t, "vault-bearer-1")

	upstreamHost := strings.TrimPrefix(pt.upstream.URL, "https://")
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != ConfigPath || r.Header.Get("Authorization") != "Bearer "+testProxyToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(ServerConfig{PollSeconds: 60, Rules: []Rule{{
			Name: "GITHUB", Host: upstreamHost, AllowedMethods: []string{"GET"}, PathPrefixes: []string{"/user"},
			Vault: &VaultSource{Address: pt.vault.server.URL, Namespace: "admin", AuthMount: "jwt", Role: "oz-agent", SecretPath: "secret/data/github", Field: "token", JWT: testJWT},
		}}})
	}))
	t.Cleanup(control.Close)

	ca, caCert := testCA(t)
	pt.caSubject = caCert.Subject.CommonName
	upstreamTransport := pt.upstream.Client().Transport.(*http.Transport).Clone()
	pool := x509.NewCertPool()
	pool.AddCert(pt.upstream.Certificate())
	pool.AddCert(pt.other.Certificate())
	upstreamTransport.TLSClientConfig = &tls.Config{RootCAs: pool}
	proxy, err := New(Options{ServerURL: control.URL, ProxyToken: testProxyToken, SessionToken: testSession, CA: ca, Upstream: upstreamTransport, Log: pt.log})
	if err != nil {
		t.Fatal(err)
	}
	if err := proxy.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	pt.proxy = proxy
	pt.server = httptest.NewServer(proxy)
	t.Cleanup(pt.server.Close)

	pt.roots = x509.NewCertPool()
	pt.roots.AddCert(caCert)
	pt.roots.AddCert(pt.other.Certificate())
	return pt
}

func (pt *proxyTest) client(session string) *http.Client {
	proxyURL, _ := url.Parse(pt.server.URL)
	proxyURL.User = url.UserPassword("oz", session)
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		Proxy:           http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{RootCAs: pt.roots},
	}}
}

func (pt *proxyTest) do(t *testing.T, client *http.Client, method, target string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp
}

func (pt *proxyTest) expectUpstream(t *testing.T, path, authorization string) {
	t.Helper()
	select {
	case got := <-pt.seen:
		if got.path != path || got.authorization != authorization {
			t.Fatalf("upstream saw path %q authorization %q, want %q %q", got.path, got.authorization, path, authorization)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach upstream")
	}
}

func (pt *proxyTest) expectNoUpstream(t *testing.T) {
	t.Helper()
	select {
	case got := <-pt.seen:
		t.Fatalf("denied request reached upstream: %+v", got)
	default:
	}
}

func TestProxyInjectsVaultCredentialAndPicksUpRotation(t *testing.T) {
	pt := newProxyTest(t)
	client := pt.client(testSession)
	resp := pt.do(t, client, http.MethodGet, pt.upstream.URL+"/user/repos")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if issuer := resp.TLS.PeerCertificates[0].Issuer.CommonName; issuer != pt.caSubject {
		t.Fatalf("credential host certificate issued by %q, want the execution CA", issuer)
	}
	pt.expectUpstream(t, "/user/repos", "Bearer vault-bearer-1")

	pt.vault.set(func(v *fakeVault) { v.value = "vault-bearer-2" })
	if err := pt.proxy.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	pt.do(t, client, http.MethodGet, pt.upstream.URL+"/user")
	pt.expectUpstream(t, "/user", "Bearer vault-bearer-2")
	if logins := pt.vault.loginCount(); logins != 1 {
		t.Fatalf("vault logins = %d, want the cached token to be reused", logins)
	}

	pt.vault.set(func(v *fakeVault) { v.token = "revoked" })
	if err := pt.proxy.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh after token revocation: %v", err)
	}
	if logins := pt.vault.loginCount(); logins != 2 {
		t.Fatalf("vault logins = %d, want a new login after revocation", logins)
	}

	waitForLog(t, pt.log, `"decision":"credential"`)
	for _, secret := range []string{"vault-bearer-1", "vault-bearer-2", testJWT, testSession, testProxyToken, "vault-token"} {
		if strings.Contains(pt.log.String(), secret) {
			t.Fatalf("log contains secret %q", secret)
		}
	}
}

func TestProxyDeniesRequestsOutsidePolicy(t *testing.T) {
	pt := newProxyTest(t)
	client := pt.client(testSession)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/user"},
		{http.MethodGet, "/users"},
		{http.MethodGet, "/repos/x"},
		{http.MethodGet, "/user/../repos"},
		{http.MethodGet, "/user/a%2Fb"},
	} {
		if resp := pt.do(t, client, tc.method, pt.upstream.URL+tc.path); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s status = %d, want 403", tc.method, tc.path, resp.StatusCode)
		}
	}
	pt.expectNoUpstream(t)
}

func TestProxyTunnelsOtherHostsWithoutInterception(t *testing.T) {
	pt := newProxyTest(t)
	resp := pt.do(t, pt.client(testSession), http.MethodGet, pt.other.URL+"/user")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if issuer := resp.TLS.PeerCertificates[0].Issuer.CommonName; issuer == pt.caSubject {
		t.Fatal("proxy intercepted a host without a credential")
	}
	pt.expectUpstream(t, "/user", "")
	waitForLog(t, pt.log, `"decision":"tunnel"`)
}

func TestProxyPlainHTTP(t *testing.T) {
	pt := newProxyTest(t)
	client := pt.client(testSession)
	plain := strings.Replace(pt.plain.URL, "127.0.0.1", "localhost", 1)
	if resp := pt.do(t, client, http.MethodGet, plain+"/x"); resp.StatusCode != http.StatusOK {
		t.Fatalf("plain forward status = %d", resp.StatusCode)
	}
	pt.expectUpstream(t, "/x", "")
	if resp := pt.do(t, client, http.MethodGet, "http://127.0.0.1:1/user"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("plaintext request to a credential host status = %d, want 403", resp.StatusCode)
	}
}

func TestProxyRequiresSession(t *testing.T) {
	pt := newProxyTest(t)
	if _, err := pt.client("agv_wrong").Get(pt.upstream.URL + "/user"); err == nil || !strings.Contains(err.Error(), "Proxy Authentication Required") {
		t.Fatalf("wrong session error = %v", err)
	}
	pt.expectNoUpstream(t)
}

func TestProxyStopsUsingExpiredCredentials(t *testing.T) {
	pt := newProxyTest(t)
	pt.proxy.state.Store(&snapshot{byHost: pt.proxy.state.Load().byHost, expires: time.Now().Add(-time.Second)})
	if resp := pt.do(t, pt.client(testSession), http.MethodGet, pt.upstream.URL+"/user"); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 after the lease ends", resp.StatusCode)
	}
	pt.expectNoUpstream(t)
}

func TestRefreshFailsClosed(t *testing.T) {
	pt := newProxyTest(t)
	pt.vault.set(func(v *fakeVault) { v.kvPaths = map[string]bool{} })
	pt.vault.set(func(v *fakeVault) { v.token = "revoked" })
	if err := pt.proxy.Refresh(context.Background()); err == nil {
		t.Fatal("refresh succeeded without the Vault secret")
	}
	pt.do(t, pt.client(testSession), http.MethodGet, pt.upstream.URL+"/user")
	pt.expectUpstream(t, "/user", "Bearer vault-bearer-1")

	ca, _ := testCA(t)
	bad, err := New(Options{ServerURL: "http://127.0.0.1:1", ProxyToken: "wcp_private-capability", SessionToken: testSession, CA: ca})
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.Refresh(context.Background()); err == nil || strings.Contains(err.Error(), "private-capability") {
		t.Fatalf("unreachable server error = %v", err)
	}
}

func TestVaultClientReadsKVVersion1(t *testing.T) {
	vault := newFakeVault(t, "kv1-bearer")
	client := &vaultClient{http: vault.server.Client(), now: time.Now, tokens: map[string]vaultToken{}}
	value, err := client.read(context.Background(), &VaultSource{Address: vault.server.URL, Namespace: "admin", AuthMount: "jwt", Role: "oz-agent", SecretPath: "kv1/github", Field: "token", JWT: testJWT})
	if err != nil || value != "kv1-bearer" {
		t.Fatalf("value = %q, err = %v", value, err)
	}
	if _, err := client.read(context.Background(), &VaultSource{Address: vault.server.URL, Namespace: "admin", AuthMount: "jwt", Role: "oz-agent", SecretPath: "kv1/github", Field: "missing", JWT: testJWT}); err == nil {
		t.Fatal("missing field was accepted")
	}
	if _, err := client.read(context.Background(), &VaultSource{Address: vault.server.URL, Namespace: "admin", AuthMount: "jwt", Role: "other", SecretPath: "kv1/github", Field: "token", JWT: testJWT}); err == nil {
		t.Fatal("rejected login was accepted")
	}
}

func waitForLog(t *testing.T, log *syncBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(log.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("log missing %s:\n%s", want, log.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
