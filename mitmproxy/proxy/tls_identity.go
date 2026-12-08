package proxy

import (
	"crypto/tls"
	"fmt"
	"net"
	"strings"
)

// tlsIdentity preserves an explicit SNI. IP clients normally omit SNI, so both
// certificate issuance and upstream verification must then use the CONNECT
// authority, never the proxy's dial address (which may be an intermediate hop).
func tlsIdentity(serverName, authority string) (string, error) {
	name := serverName
	if name == "" {
		name = authority
		if host, _, err := net.SplitHostPort(authority); err == nil {
			name = host
		}
	}
	if name == "" || name != strings.TrimSpace(name) || strings.ContainsAny(name, " /\\@?#\x00\r\n\t") {
		return "", fmt.Errorf("TLS target identity is missing or invalid")
	}
	if strings.ContainsAny(name, ":[]") && net.ParseIP(name) == nil {
		return "", fmt.Errorf("TLS target identity is not a hostname or IP address")
	}
	return name, nil
}

func (a *interceptor) certificateForTarget(serverName, authority string) (*tls.Certificate, error) {
	name, err := tlsIdentity(serverName, authority)
	if err != nil {
		return nil, err
	}
	return a.ca.GetCert(name)
}
