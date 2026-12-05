// Package browserproxy is the egress enforcement below the browser: a forward
// proxy the vendor session is pointed at whenever a run carries a domain
// allowlist. The browser model reasons above it, the vendor's Chromium runs
// inside it, and this proxy decides — per run, per CONNECT — which network
// destinations exist at all, so a redirect or a link click cannot escape the
// policy the way an after-the-fact URL check can miss.
//
// V1 admits HTTPS only (CONNECT to port 443): a restricted run browsing a
// plain-http destination is refused rather than tunneled unencrypted. Requests
// authenticate with a per-run credential minted at session start and revoked
// at settle; destination hosts are canonicalized and suffix-matched against
// the run's allowlist; resolved addresses are vetted against loopback,
// private, and link-local ranges and the vetted IP is what gets dialed — a
// DNS rebind cannot swap the target after the check. Logs carry run id, host,
// and decision only; never paths or bodies.
package browserproxy

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	connectPort   = "443"
	dialTimeout   = 15 * time.Second
	tunnelTimeout = 2 * time.Hour
)

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"), netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("100::/64"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

// Config assembles a Proxy.
type Config struct {
	// Addr is the listen address (":3128").
	Addr string
	// PublicURL is how the vendor's browser reaches this proxy
	// ("proxy.internal.example:3128") — the host:port placed into each run's
	// proxy URL. Required because the listen address is rarely the reachable
	// one.
	PublicURL string
	// Resolve overrides DNS resolution (tests). Nil uses the system resolver.
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	// Dial overrides the outbound dial (tests). Nil uses a net.Dialer.
	Dial   func(ctx context.Context, network, addr string) (net.Conn, error)
	Logger *slog.Logger
}

// grant is one run's live authorization.
type grant struct {
	token   string
	domains []string
}

// Proxy is the run-scoped forward proxy. Construct with New, Start it once,
// Authorize each run, and Stop at shutdown.
type Proxy struct {
	cfg     Config
	logger  *slog.Logger
	mu      sync.Mutex
	grants  map[string]grant
	server  *http.Server
	listens net.Listener
}

// New validates cfg and builds the proxy.
func New(cfg Config) (*Proxy, error) {
	if cfg.Addr == "" {
		return nil, errors.New("browserproxy: Config.Addr is required")
	}
	if cfg.PublicURL == "" {
		return nil, errors.New("browserproxy: Config.PublicURL is required")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Proxy{cfg: cfg, logger: logger, grants: make(map[string]grant)}, nil
}

// Start binds the listener and serves until Stop.
func (p *Proxy) Start() error {
	ln, err := net.Listen("tcp", p.cfg.Addr)
	if err != nil {
		return fmt.Errorf("browserproxy: listen %s: %w", p.cfg.Addr, err)
	}
	p.listens = ln
	p.server = &http.Server{
		Handler:           http.HandlerFunc(p.handle),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		if err := p.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.logger.Error("browserproxy: serve", "error", err)
		}
	}()
	return nil
}

// Addr is the bound listen address, available after Start (tests bind ":0").
func (p *Proxy) Addr() string {
	if p.listens == nil {
		return ""
	}
	return p.listens.Addr().String()
}

// Stop closes the listener and drains connections.
func (p *Proxy) Stop(ctx context.Context) error {
	if p.server == nil {
		return nil
	}
	return p.server.Shutdown(ctx)
}

// Authorize mints a run's proxy credential and registers its allowlist,
// returning the proxy URL to hand the vendor session and the revocation the
// caller runs at settle. The token is single-purpose and never persisted.
func (p *Proxy) Authorize(runID string, domains []string) (proxyURL string, revoke func(), err error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, fmt.Errorf("browserproxy: mint token: %w", err)
	}
	token := hex.EncodeToString(raw)

	p.mu.Lock()
	p.grants[runID] = grant{token: token, domains: canonicalizeAll(domains)}
	p.mu.Unlock()

	u := url.URL{Scheme: "http", Host: p.cfg.PublicURL, User: url.UserPassword(runID, token)}
	return u.String(), func() {
		p.mu.Lock()
		delete(p.grants, runID)
		p.mu.Unlock()
	}, nil
}

func (p *Proxy) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		// V1 is HTTPS-only: plain-http browsing under a domain restriction is
		// refused, not tunneled unencrypted.
		http.Error(w, "only CONNECT is supported", http.StatusMethodNotAllowed)
		return
	}
	runID, ok := p.authenticate(r)
	if !ok {
		w.Header().Set("Proxy-Authenticate", `Basic realm="shadway-browser"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		p.deny(w, runID, r.Host, "malformed target")
		return
	}
	host = canonicalize(host)
	if port != connectPort {
		p.deny(w, runID, host, "port not allowed")
		return
	}
	if !p.allowed(runID, host) {
		p.deny(w, runID, host, "host not in allowlist")
		return
	}
	addr, err := p.vetted(r.Context(), host)
	if err != nil {
		p.deny(w, runID, host, err.Error())
		return
	}

	upstream, err := p.dial(r.Context(), net.JoinHostPort(addr.String(), port))
	if err != nil {
		p.logger.Warn("browserproxy: dial failed", "run", runID, "host", host)
		http.Error(w, "upstream unreachable", http.StatusBadGateway)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	client, _, err := hj.Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	_ = client.SetDeadline(time.Now().Add(tunnelTimeout))
	_ = upstream.SetDeadline(time.Now().Add(tunnelTimeout))
	_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	p.logger.Info("browserproxy: connect", "run", runID, "host", host, "decision", "allow")

	done := make(chan struct{}, 2)
	tunnel := func(dst io.WriteCloser, src io.ReadCloser) {
		_, _ = io.Copy(dst, src)
		dst.Close()
		src.Close()
		done <- struct{}{}
	}
	go tunnel(upstream, client)
	go tunnel(client, upstream)
	<-done
	<-done
}

// authenticate resolves the Proxy-Authorization credential to a live run
// grant. Token comparison is constant-time.
func (p *Proxy) authenticate(r *http.Request) (string, bool) {
	raw, found := strings.CutPrefix(r.Header.Get("Proxy-Authorization"), "Basic ")
	if !found {
		return "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	runID, token, ok := strings.Cut(string(decoded), ":")
	if !ok {
		return "", false
	}
	p.mu.Lock()
	g, live := p.grants[runID]
	p.mu.Unlock()
	if !live || subtle.ConstantTimeCompare([]byte(g.token), []byte(token)) != 1 {
		return "", false
	}
	return runID, true
}

// allowed suffix-matches the canonicalized host against the run's allowlist.
// An empty allowlist admits nothing: a run without domain restrictions never
// gets routed through the proxy at all, so an empty grant here is a refusal,
// not an "allow any".
func (p *Proxy) allowed(runID, host string) bool {
	p.mu.Lock()
	g, live := p.grants[runID]
	p.mu.Unlock()
	if !live {
		return false
	}
	for _, domain := range g.domains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

// vetted resolves the host and returns one address safe to dial: public
// unicast only. The caller dials the returned IP — not the name — so a
// rebinding resolver cannot swap the destination after this check. A literal
// IP target is vetted directly.
func (p *Proxy) vetted(ctx context.Context, host string) (netip.Addr, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		if !publicUnicast(addr) {
			return netip.Addr{}, errors.New("address range not allowed")
		}
		return addr, nil
	}
	resolveCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	addrs, err := p.resolve(resolveCtx, host)
	if err != nil || len(addrs) == 0 {
		return netip.Addr{}, errors.New("resolution failed")
	}
	for _, addr := range addrs {
		if publicUnicast(addr.Unmap()) {
			return addr.Unmap(), nil
		}
	}
	return netip.Addr{}, errors.New("address range not allowed")
}

func (p *Proxy) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	if p.cfg.Resolve != nil {
		return p.cfg.Resolve(ctx, host)
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func (p *Proxy) dial(ctx context.Context, addr string) (net.Conn, error) {
	if p.cfg.Dial != nil {
		return p.cfg.Dial(ctx, "tcp", addr)
	}
	d := net.Dialer{Timeout: dialTimeout}
	return d.DialContext(ctx, "tcp", addr)
}

func (p *Proxy) deny(w http.ResponseWriter, runID, host, reason string) {
	p.logger.Info("browserproxy: connect", "run", runID, "host", host, "decision", "deny", "reason", reason)
	http.Error(w, "forbidden by run policy", http.StatusForbidden)
}

// publicUnicast reports whether addr is a plain public unicast address — the
// only kind a browser run may reach. Everything internal is refused:
// loopback, RFC1918/ULA private, link-local, multicast, unspecified.
func publicUnicast(addr netip.Addr) bool {
	if !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return false
	}
	addr = addr.Unmap()
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func canonicalize(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

func canonicalizeAll(domains []string) []string {
	out := make([]string, 0, len(domains))
	for _, d := range domains {
		if c := canonicalize(d); c != "" {
			out = append(out, c)
		}
	}
	return out
}
