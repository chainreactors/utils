package cert

import (
	"crypto/x509"
	"testing"
)

func TestCertificatesRequireIdentityAndVerifySAN(t *testing.T) {
	ca, err := NewSelfSignCAMemory()
	if err != nil {
		t.Fatal(err)
	}
	concrete := ca.(*SelfSignCA)
	for _, name := range []string{"", " ", "\t\r\n"} {
		if _, err := ca.GetCert(name); err == nil {
			t.Fatalf("GetCert accepted empty identity %q", name)
		}
		if _, err := concrete.DummyCert(name); err == nil {
			t.Fatalf("DummyCert accepted empty identity %q", name)
		}
	}
	for _, name := range []string{"192.0.2.1", "2001:db8::1", "download.example.test"} {
		cert, err := ca.GetCert(name)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := leaf.VerifyHostname(name); err != nil {
			t.Fatal(err)
		}
		again, err := ca.GetCert(name)
		if err != nil || cert != again {
			t.Fatalf("valid identity cache changed: %v", err)
		}
	}
}
