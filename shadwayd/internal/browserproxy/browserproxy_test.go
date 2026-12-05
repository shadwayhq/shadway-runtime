package browserproxy_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/browserproxy"
)

// startEcho runs a local upstream that echoes one line back.
func startEcho(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				_, _ = io.WriteString(c, "echo:"+line)
			}(conn)
		}
	}()
	return ln
}

// startProxy builds a proxy whose resolver answers every host with publicIP and
// whose dialer lands on the echo upstream — so a "public" destination is
// testable locally while the vetting logic sees the scripted addresses.
func startProxy(t *testing.T, echo net.Listener, resolveTo netip.Addr) *browserproxy.Proxy {
	t.Helper()
	p, err := browserproxy.New(browserproxy.Config{
		Addr:      "127.0.0.1:0",
		PublicURL: "proxy.internal.example:3128",
		Resolve: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{resolveTo}, nil
		},
		Dial: func(_ context.Context, network, _ string) (net.Conn, error) {
			return net.Dial(network, echo.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop(context.Background()) })
	return p
}

// connect issues one CONNECT and returns the status line and the live conn.
func connect(t *testing.T, proxyAddr, target, credential string) (string, net.Conn) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
	if credential != "" {
		req += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(credential)) + "\r\n"
	}
	req += "\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	status, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(status), conn
}

// credentialFor extracts "runID:token" from the proxy URL Authorize returned.
func credentialFor(t *testing.T, proxyURL string) string {
	t.Helper()
	u, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	pass, _ := u.User.Password()
	return u.User.Username() + ":" + pass
}

// The proxy deliberately rejects documentation ranges, so use a real public
// unicast address. The test dialer never contacts it; it redirects to the local
// echo listener after the address classification has been exercised.
var publicIP = netip.MustParseAddr("8.8.8.8")

func TestAllowedConnectTunnels(t *testing.T) {
	echo := startEcho(t)
	p := startProxy(t, echo, publicIP)
	proxyURL, revoke, err := p.Authorize("brn_run1", []string{"Portal.Example.com."})
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()

	status, conn := connect(t, p.Addr(), "portal.example.com:443", credentialFor(t, proxyURL))
	if !strings.Contains(status, "200") {
		t.Fatalf("status = %q, want 200", status)
	}
	// The tunnel is live end to end.
	if _, err := io.WriteString(conn, "ping\n"); err != nil {
		t.Fatal(err)
	}
	// Drain the header terminator then read the echo.
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(line, "echo:") {
			if line != "echo:ping\n" {
				t.Fatalf("echo = %q", line)
			}
			return
		}
		if strings.TrimSpace(line) != "" {
			continue
		}
	}
}

func TestSubdomainMatchesAllowlist(t *testing.T) {
	p := startProxy(t, startEcho(t), publicIP)
	proxyURL, revoke, _ := p.Authorize("brn_run1", []string{"example.com"})
	defer revoke()
	cred := credentialFor(t, proxyURL)

	status, _ := connect(t, p.Addr(), "app.example.com:443", cred)
	if !strings.Contains(status, "200") {
		t.Fatalf("subdomain = %q, want 200", status)
	}
	// A lookalike suffix is NOT a subdomain.
	status, _ = connect(t, p.Addr(), "evilexample.com:443", cred)
	if !strings.Contains(status, "403") {
		t.Fatalf("lookalike = %q, want 403", status)
	}
}

func TestDeniesWithoutCredential(t *testing.T) {
	p := startProxy(t, startEcho(t), publicIP)
	_, revoke, _ := p.Authorize("brn_run1", []string{"example.com"})
	defer revoke()

	if status, _ := connect(t, p.Addr(), "example.com:443", ""); !strings.Contains(status, "407") {
		t.Fatalf("no credential = %q, want 407", status)
	}
	if status, _ := connect(t, p.Addr(), "example.com:443", "brn_run1:wrong-token"); !strings.Contains(status, "407") {
		t.Fatalf("wrong token = %q, want 407", status)
	}
}

func TestDeniesAfterRevocation(t *testing.T) {
	p := startProxy(t, startEcho(t), publicIP)
	proxyURL, revoke, _ := p.Authorize("brn_run1", []string{"example.com"})
	cred := credentialFor(t, proxyURL)

	if status, _ := connect(t, p.Addr(), "example.com:443", cred); !strings.Contains(status, "200") {
		t.Fatalf("pre-revoke = %q, want 200", status)
	}
	revoke()
	if status, _ := connect(t, p.Addr(), "example.com:443", cred); !strings.Contains(status, "407") {
		t.Fatalf("post-revoke = %q, want 407", status)
	}
}

func TestDeniesDisallowedHostAndPort(t *testing.T) {
	p := startProxy(t, startEcho(t), publicIP)
	proxyURL, revoke, _ := p.Authorize("brn_run1", []string{"example.com"})
	defer revoke()
	cred := credentialFor(t, proxyURL)

	if status, _ := connect(t, p.Addr(), "evil.example.net:443", cred); !strings.Contains(status, "403") {
		t.Fatalf("foreign host = %q, want 403", status)
	}
	if status, _ := connect(t, p.Addr(), "example.com:8443", cred); !strings.Contains(status, "403") {
		t.Fatalf("odd port = %q, want 403", status)
	}
}

// TestDeniesPrivateResolution is the rebind case: an allowlisted name that
// resolves into an internal range must be refused — the check runs on the
// resolved address, and only a vetted address is ever dialed.
func TestDeniesPrivateResolution(t *testing.T) {
	for _, bad := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.1", "169.254.1.1", "::1", "fd00::1"} {
		p := startProxy(t, startEcho(t), netip.MustParseAddr(bad))
		proxyURL, revoke, _ := p.Authorize("brn_run1", []string{"example.com"})
		cred := credentialFor(t, proxyURL)
		if status, _ := connect(t, p.Addr(), "example.com:443", cred); !strings.Contains(status, "403") {
			t.Errorf("resolution to %s = %q, want 403", bad, status)
		}
		revoke()
	}
}
