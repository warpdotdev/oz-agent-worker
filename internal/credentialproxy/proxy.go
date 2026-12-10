// Package credentialproxy implements the per-execution HTTP proxy that adds brokered bearer
// credentials to matching HTTPS requests. The agent uses the proxy but never receives a credential.
package credentialproxy

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Command is the oz-agent-worker argument that runs the proxy instead of a worker.
	Command = "credential-proxy"
	// Port is the proxy's listening port on the execution network.
	Port = 17323
	// CACertPath and CAKeyPath hold the per-execution CA that signs the proxy's leaf certificates.
	CACertPath = "/tmp/ca.pem"
	CAKeyPath  = "/tmp/ca-key.pem"
	// ReadyPath exists after the proxy loads its first configuration and every credential.
	ReadyPath = "/tmp/oz-credential-proxy-ready"
	// ConfigPath is the warp-server endpoint that returns the execution's credential rules.
	ConfigPath = "/api/v1/credential-proxy/config"
	// ReadyCheckPath is the warp-server endpoint that reports whether the execution is active.
	ReadyCheckPath = "/api/v1/credential-proxy/ready"

	EnvServerURL  = "OZ_CREDENTIAL_PROXY_SERVER_URL"
	EnvProxyToken = "OZ_CREDENTIAL_PROXY_TOKEN"
	EnvSession    = "OZ_CREDENTIAL_PROXY_SESSION"

	defaultPollInterval = 60 * time.Second
	// A lease of three polls keeps credentials through a single failed refresh.
	leasePolls = 3
)

// Rule is one credential grant that warp-server returns for the execution.
type Rule struct {
	Name           string       `json:"name"`
	Host           string       `json:"host"`
	AllowedMethods []string     `json:"allowed_methods"`
	PathPrefixes   []string     `json:"path_prefixes"`
	BearerToken    string       `json:"bearer_token,omitempty"`
	Vault          *VaultSource `json:"vault,omitempty"`
}

// ServerConfig is the warp-server configuration response.
type ServerConfig struct {
	PollSeconds int    `json:"poll_seconds"`
	Rules       []Rule `json:"rules"`
}

type credential struct {
	methods  []string
	prefixes []string
	token    string
}

type snapshot struct {
	byHost  map[string]*credential
	expires time.Time
}

// Options configures a Proxy. Upstream, Dial, and HTTPClient are optional.
type Options struct {
	ServerURL    string
	ProxyToken   string
	SessionToken string
	CA           tls.Certificate
	Upstream     http.RoundTripper
	Dial         func(ctx context.Context, network, address string) (net.Conn, error)
	HTTPClient   *http.Client
	Log          io.Writer
}

// Proxy is an HTTP forward proxy. It intercepts TLS only for hosts that have a credential and
// tunnels every other CONNECT request unchanged.
type Proxy struct {
	serverURL  string
	proxyToken string
	session    string
	ca         *x509.Certificate
	caKey      any
	leafKey    *ecdsa.PrivateKey
	control    *http.Client
	upstream   http.RoundTripper
	dial       func(ctx context.Context, network, address string) (net.Conn, error)
	vault      *vaultClient
	now        func() time.Time

	logMu sync.Mutex
	log   *json.Encoder

	state atomic.Pointer[snapshot]
	poll  atomic.Int64

	certMu sync.Mutex
	certs  map[string]*tls.Certificate
}

// New validates the options and returns a proxy with no credentials loaded.
func New(opts Options) (*Proxy, error) {
	server, err := url.Parse(opts.ServerURL)
	if err != nil || server.Host == "" || (server.Scheme != "https" && server.Scheme != "http") {
		return nil, errors.New("invalid server URL")
	}
	if opts.ProxyToken == "" || opts.SessionToken == "" {
		return nil, errors.New("proxy and session tokens are required")
	}
	if len(opts.CA.Certificate) == 0 || opts.CA.PrivateKey == nil {
		return nil, errors.New("CA certificate and key are required")
	}
	ca, err := x509.ParseCertificate(opts.CA.Certificate[0])
	if err != nil || !ca.IsCA {
		return nil, errors.New("invalid CA certificate")
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout:       15 * time.Second,
			Transport:     &http.Transport{Proxy: nil, TLSHandshakeTimeout: 10 * time.Second},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	upstream := opts.Upstream
	if upstream == nil {
		upstream = &http.Transport{Proxy: nil, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second}
	}
	dial := opts.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 15 * time.Second}).DialContext
	}
	logWriter := opts.Log
	if logWriter == nil {
		logWriter = io.Discard
	}
	p := &Proxy{
		serverURL:  strings.TrimSuffix(server.String(), "/"),
		proxyToken: opts.ProxyToken,
		session:    opts.SessionToken,
		ca:         ca,
		caKey:      opts.CA.PrivateKey,
		leafKey:    leafKey,
		control:    client,
		upstream:   upstream,
		dial:       dial,
		vault:      &vaultClient{http: client, now: time.Now, tokens: make(map[string]vaultToken)},
		now:        time.Now,
		log:        json.NewEncoder(logWriter),
		certs:      make(map[string]*tls.Certificate),
	}
	p.poll.Store(int64(defaultPollInterval))
	return p, nil
}

// PollInterval returns the refresh interval that warp-server last requested.
func (p *Proxy) PollInterval() time.Duration {
	return time.Duration(p.poll.Load())
}

// Refresh loads the execution's rules from warp-server and every credential value. On failure,
// the proxy keeps the previous credentials until their lease ends.
func (p *Proxy) Refresh(ctx context.Context) error {
	cfg, err := p.fetchConfig(ctx)
	if err != nil {
		return err
	}
	byHost := make(map[string]*credential, len(cfg.Rules))
	for _, rule := range cfg.Rules {
		token := rule.BearerToken
		if rule.Vault != nil {
			if token, err = p.vault.read(ctx, rule.Vault); err != nil {
				return fmt.Errorf("credential %s: %w", rule.Name, err)
			}
		}
		if token == "" || strings.ContainsAny(token, " \t\r\n") {
			return fmt.Errorf("credential %s has no usable bearer value", rule.Name)
		}
		byHost[canonicalHost(rule.Host)] = &credential{methods: rule.AllowedMethods, prefixes: rule.PathPrefixes, token: token}
	}
	poll := time.Duration(cfg.PollSeconds) * time.Second
	if poll < 5*time.Second || poll > 10*time.Minute {
		poll = defaultPollInterval
	}
	p.poll.Store(int64(poll))
	p.state.Store(&snapshot{byHost: byHost, expires: p.now().Add(leasePolls * poll)})
	return nil
}

func (p *Proxy) fetchConfig(ctx context.Context) (*ServerConfig, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.serverURL+ConfigPath, strings.NewReader("{}"))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.proxyToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.control.Do(req)
	if err != nil {
		return nil, errors.New("warp-server configuration request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("warp-server configuration returned status %d", resp.StatusCode)
	}
	var cfg ServerConfig
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&cfg); err != nil {
		return nil, errors.New("invalid warp-server configuration")
	}
	return &cfg, nil
}

// RefreshLoop refreshes credentials at the requested interval until ctx ends.
func (p *Proxy) RefreshLoop(ctx context.Context) {
	for {
		timer := time.NewTimer(p.PollInterval())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if err := p.Refresh(ctx); err != nil && ctx.Err() == nil {
			p.logEvent(map[string]any{"event": "refresh_failed", "error": err.Error()})
		}
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !p.authorized(r.Header.Get("Proxy-Authorization")) {
		w.Header().Set("Proxy-Authenticate", `Basic realm="oz-credential-proxy"`)
		p.reject(w, r.Host, r.Method, "", "unauthorized", http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		p.connect(w, r)
		return
	}
	if r.URL.Scheme != "http" || r.URL.Host == "" {
		p.reject(w, r.Host, r.Method, r.URL.Path, "bad_request", http.StatusBadRequest)
		return
	}
	if p.coversHostname(r.URL.Hostname()) {
		p.reject(w, r.URL.Host, r.Method, r.URL.Path, "denied", http.StatusForbidden)
		return
	}
	forward := &httputil.ReverseProxy{
		Rewrite:      func(*httputil.ProxyRequest) {},
		Transport:    p.upstream,
		ErrorLog:     discardLog,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	}
	sw := &statusWriter{ResponseWriter: w}
	forward.ServeHTTP(sw, r)
	p.logRequest(r.URL.Host, r.Method, r.URL.Path, "forward", sw.code())
}

func (p *Proxy) authorized(header string) bool {
	scheme, encoded, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return false
	}
	_, password, ok := strings.Cut(string(raw), ":")
	return ok && subtle.ConstantTimeCompare([]byte(password), []byte(p.session)) == 1
}

func (p *Proxy) covers(authority string) bool {
	snap := p.state.Load()
	return snap != nil && snap.byHost[canonicalHost(authority)] != nil
}

func (p *Proxy) coversHostname(hostname string) bool {
	snap := p.state.Load()
	if snap == nil {
		return false
	}
	for host := range snap.byHost {
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		}
		if strings.EqualFold(host, hostname) {
			return true
		}
	}
	return false
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	authority := r.Host
	if _, _, err := net.SplitHostPort(authority); err != nil {
		p.reject(w, authority, r.Method, "", "bad_request", http.StatusBadRequest)
		return
	}
	var upstream net.Conn
	intercept := p.covers(authority)
	if !intercept {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		conn, err := p.dial(ctx, "tcp", authority)
		cancel()
		if err != nil {
			p.reject(w, authority, r.Method, "", "tunnel", http.StatusBadGateway)
			return
		}
		upstream = conn
	}
	conn, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		if upstream != nil {
			_ = upstream.Close()
		}
		return
	}
	client := &bufferedConn{Conn: conn, reader: buffered.Reader}
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = client.Close()
		if upstream != nil {
			_ = upstream.Close()
		}
		return
	}
	if intercept {
		p.intercept(client, authority)
		return
	}
	p.logRequest(authority, r.Method, "", "tunnel", http.StatusOK)
	pipe(client, upstream)
}

func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(a, b); done <- struct{}{} }()
	go func() { _, _ = io.Copy(b, a); done <- struct{}{} }()
	<-done
	_ = a.Close()
	_ = b.Close()
	<-done
}

func (p *Proxy) intercept(client net.Conn, authority string) {
	hostname, _, _ := net.SplitHostPort(authority)
	tlsConn := tls.Server(client, &tls.Config{
		MinVersion:     tls.VersionTLS12,
		NextProtos:     []string{"http/1.1"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return p.certificate(hostname) },
	})
	server := &http.Server{Handler: p.injector(authority), ReadHeaderTimeout: 30 * time.Second, ErrorLog: discardLog}
	_ = server.Serve(newOneConnListener(tlsConn))
}

func (p *Proxy) injector(authority string) http.Handler {
	upstream := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "https"
			pr.Out.URL.Host = authority
			pr.Out.Host = ""
		},
		Transport:    p.upstream,
		ErrorLog:     discardLog,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	}
	host := canonicalHost(authority)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snap := p.state.Load()
		cred := snap.byHost[host]
		switch {
		case cred == nil:
			p.reject(w, authority, r.Method, r.URL.Path, "denied", http.StatusForbidden)
			return
		case !p.now().Before(snap.expires):
			p.reject(w, authority, r.Method, r.URL.Path, "expired", http.StatusServiceUnavailable)
			return
		case !cred.allows(r):
			p.reject(w, authority, r.Method, r.URL.Path, "denied", http.StatusForbidden)
			return
		}
		r.Header.Set("Authorization", "Bearer "+cred.token)
		sw := &statusWriter{ResponseWriter: w}
		upstream.ServeHTTP(sw, r)
		p.logRequest(authority, r.Method, r.URL.Path, "credential", sw.code())
	})
}

// allows matches the method and a path prefix on segment boundaries. Paths that are not in clean,
// unencoded form are denied so that the upstream cannot interpret them differently.
func (c *credential) allows(r *http.Request) bool {
	if !slices.Contains(c.methods, r.Method) || r.URL.RawPath != "" {
		return false
	}
	p := r.URL.Path
	if !strings.HasPrefix(p, "/") || (p != "/" && path.Clean(p) != strings.TrimSuffix(p, "/")) {
		return false
	}
	for _, prefix := range c.prefixes {
		trimmed := strings.TrimSuffix(prefix, "/")
		if prefix == "/" || p == trimmed || strings.HasPrefix(p, trimmed+"/") {
			return true
		}
	}
	return false
}

func (p *Proxy) certificate(hostname string) (*tls.Certificate, error) {
	p.certMu.Lock()
	defer p.certMu.Unlock()
	if cert := p.certs[hostname]; cert != nil && p.now().Before(cert.Leaf.NotAfter.Add(-time.Hour)) {
		return cert, nil
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	notAfter := p.now().Add(24 * time.Hour)
	if p.ca.NotAfter.Before(notAfter) {
		notAfter = p.ca.NotAfter
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		NotBefore:    p.now().Add(-time.Minute),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(hostname); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{hostname}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, p.ca, &p.leafKey.PublicKey, p.caKey)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	cert := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: p.leafKey, Leaf: leaf}
	p.certs[hostname] = cert
	return cert, nil
}

func (p *Proxy) reject(w http.ResponseWriter, host, method, requestPath, decision string, status int) {
	http.Error(w, http.StatusText(status), status)
	p.logRequest(host, method, requestPath, decision, status)
}

func (p *Proxy) logRequest(host, method, requestPath, decision string, status int) {
	p.logEvent(map[string]any{"event": "request", "host": host, "method": method, "path": requestPath, "decision": decision, "status": status})
}

func (p *Proxy) logEvent(fields map[string]any) {
	fields["time"] = p.now().UTC().Format(time.RFC3339Nano)
	p.logMu.Lock()
	defer p.logMu.Unlock()
	_ = p.log.Encode(fields)
}

func canonicalHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ":443")
}

var discardLog = log.New(io.Discard, "", 0)

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) code() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.reader.Read(b) }

// oneConnListener serves a single connection and stops accepting once that connection closes.
type oneConnListener struct {
	mu       sync.Mutex
	conn     net.Conn
	accepted bool
	closed   chan struct{}
}

type closeNotifyConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *closeNotifyConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func newOneConnListener(conn net.Conn) *oneConnListener {
	closed := make(chan struct{})
	return &oneConnListener{conn: &closeNotifyConn{Conn: conn, closed: closed}, closed: closed}
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if !l.accepted {
		l.accepted = true
		l.mu.Unlock()
		return l.conn, nil
	}
	l.mu.Unlock()
	<-l.closed
	return nil, net.ErrClosed
}

func (l *oneConnListener) Close() error   { return nil }
func (l *oneConnListener) Addr() net.Addr { return l.conn.LocalAddr() }
