package proxy

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func identityTestProxy(t *testing.T, upstreamFirst bool) (*Proxy, *url.URL, string, []byte) {
	t.Helper()
	payload := []byte("reference attachment\n\x00\xff")
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/dl/refs/test" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(payload)
	}))
	t.Cleanup(target.Close)
	p, err := NewProxy(&Options{
		Addr: "127.0.0.1:0", CaRootPath: t.TempDir(),
		// Only the isolated upstream uses httptest's self-signed certificate.
		// The downloading client always validates the proxy certificate and identity.
		SslInsecure: true,
		Dialer: func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, target.Listener.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.AddAddon(NewUpstreamCertAddon(upstreamFirst))
	addr, _, err := p.StartAsync()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = p.Shutdown(ctx)
	})
	proxyURL, err := url.Parse("http://" + addr.String())
	if err != nil {
		t.Fatal(err)
	}
	return p, proxyURL, target.URL, payload
}

func TestTLSIdentityThroughCONNECT(t *testing.T) {
	for _, upstreamFirst := range []bool{true, false} {
		mode := "lazy"
		if upstreamFirst {
			mode = "upstream-first"
		}
		t.Run(mode, func(t *testing.T) {
			p, proxyURL, _, want := identityTestProxy(t, upstreamFirst)
			roots := x509.NewCertPool()
			ca := p.GetCertificate()
			roots.AddCert(&ca)
			for _, tc := range []struct{ name, target, serverName string }{
				{"IPv4-without-SNI", "192.0.2.10", ""},
				{"IPv6-without-SNI", "2001:db8::7", ""},
				{"DNS-with-SNI", "download.example.test", ""},
				{"SNI-precedes-CONNECT-IP", "192.0.2.11", "download.example.test"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: tc.serverName}}
					defer transport.CloseIdleConnections()
					client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
					response, err := client.Get("https://" + net.JoinHostPort(tc.target, "443") + "/dl/refs/test")
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = response.Body.Close() }()
					got, err := io.ReadAll(response.Body)
					if err != nil || response.StatusCode != http.StatusOK || !bytes.Equal(got, want) {
						t.Fatalf("status=%d body=%q error=%v", response.StatusCode, got, err)
					}
					expected := tc.serverName
					if expected == "" {
						expected = tc.target
					}
					leaf := response.TLS.PeerCertificates[0]
					if err := leaf.VerifyHostname(expected); err != nil {
						t.Fatal(err)
					}
					if ip := net.ParseIP(expected); ip != nil && len(leaf.IPAddresses) != 1 {
						t.Fatalf("IP identity missing from SAN: %+v", leaf)
					}
					if len(response.TLS.VerifiedChains) == 0 {
						t.Fatal("TLS certificate verification was bypassed")
					}
				})
			}
		})
	}
}

func TestSystemCurlDownloadsIPThroughProxy(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("system curl unavailable")
	}
	for _, upstreamFirst := range []bool{true, false} {
		mode := "lazy"
		if upstreamFirst {
			mode = "upstream-first"
		}
		t.Run(mode, func(t *testing.T) {
			p, proxyURL, target, want := identityTestProxy(t, upstreamFirst)
			ca := p.GetCertificate()
			caPath := filepath.Join(t.TempDir(), "ca.pem")
			if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, curl, "--fail", "--silent", "--show-error", "--proxy", proxyURL.String(), "--noproxy", "", "--cacert", caPath, target+"/dl/refs/test")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			got, err := cmd.Output()
			if err != nil {
				t.Fatalf("strict curl: %v: %s", err, stderr.String())
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("attachment bytes changed: %q", got)
			}
		})
	}
}

func TestTLSIdentitySelection(t *testing.T) {
	for _, tc := range []struct{ name, sni, authority, want string }{
		{"SNI", "download.example.test", "192.0.2.1:443", "download.example.test"},
		{"IPv4", "", "192.0.2.1:443", "192.0.2.1"},
		{"IPv6", "", "[2001:db8::1]:8443", "2001:db8::1"},
		{"DNS without SNI", "", "download.example.test:443", "download.example.test"},
		{"bare IPv4", "", "192.0.2.1", "192.0.2.1"},
		{"bare IPv6", "", "2001:db8::1", "2001:db8::1"},
		{"bare DNS", "", "download.example.test", "download.example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tlsIdentity(tc.sni, tc.authority)
			if err != nil || got != tc.want {
				t.Fatalf("identity=%q want=%q err=%v", got, tc.want, err)
			}
		})
	}
	for _, authority := range []string{"", ":443", " ", "[::1", "bad:target:443", "https://host:443", "user@host:443", "host/path:443"} {
		if name, err := tlsIdentity("", authority); err == nil {
			t.Fatalf("accepted invalid CONNECT identity %q as %q", authority, name)
		}
	}
	if _, err := tlsIdentity(" ", "valid.example.test:443"); err == nil {
		t.Fatal("accepted empty SNI identity")
	}
}

// A subprocess gives upstream verification an isolated system trust store.
// Both sides validate TLS, and a wrong CONNECT identity must remain rejected.
func TestTLSUpstreamVerification(t *testing.T) {
	const fixtureEnv = "MITMPROXY_TEST_UPSTREAM_URL"
	if target := os.Getenv(fixtureEnv); target != "" {
		targetURL, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		for _, upstreamFirst := range []bool{true, false} {
			mode := "lazy"
			if upstreamFirst {
				mode = "upstream-first"
			}
			t.Run(mode, func(t *testing.T) {
				p, err := NewProxy(&Options{
					Addr: "127.0.0.1:0", CaRootPath: t.TempDir(), SslInsecure: false,
					Dialer: func(ctx context.Context, network, address string) (net.Conn, error) {
						return (&net.Dialer{}).DialContext(ctx, network, targetURL.Host)
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				p.AddAddon(NewUpstreamCertAddon(upstreamFirst))
				addr, _, err := p.StartAsync()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = p.Shutdown(context.Background()) }()
				proxyURL, err := url.Parse("http://" + addr.String())
				if err != nil {
					t.Fatal(err)
				}
				roots := x509.NewCertPool()
				ca := p.GetCertificate()
				roots.AddCert(&ca)
				transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: roots}}
				defer transport.CloseIdleConnections()
				client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
				response, err := client.Get(target + "/dl/refs/test")
				if err != nil {
					t.Fatalf("trusted IP upstream failed: %v", err)
				}
				body, readErr := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if readErr != nil || response.StatusCode != http.StatusOK || string(body) != "strict upstream attachment" {
					t.Fatalf("trusted upstream status=%d body=%q err=%v", response.StatusCode, body, readErr)
				}
				response, err = client.Get("https://192.0.2.99:443/dl/refs/test")
				if err == nil {
					defer func() { _ = response.Body.Close() }()
					if response.StatusCode < 500 {
						t.Fatalf("accepted upstream IP mismatch: status %d", response.StatusCode)
					}
				}
			})
		}
		return
	}
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "strict upstream attachment")
	}))
	defer target.Close()
	caPath := filepath.Join(t.TempDir(), "upstream-ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: target.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTLSUpstreamVerification$", "-test.v", "-test.timeout=20s")
	cmd.Env = append(os.Environ(), fixtureEnv+"="+target.URL, "SSL_CERT_FILE="+caPath, "SSL_CERT_DIR="+t.TempDir())
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("strict upstream verification: %v\n%s", err, output)
	}
	t.Log(string(output))
}
