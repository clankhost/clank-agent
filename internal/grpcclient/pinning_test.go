package grpcclient

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"math/big"
	"testing"
	"time"
)

type testCert struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// issue creates a certificate signed by parent, or a self-signed CA if nil.
func issue(t *testing.T, parent *testCert, host string) *testCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "test " + host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	signer := &testCert{tmpl, key}
	if parent == nil {
		tmpl.IsCA, tmpl.BasicConstraintsValid, tmpl.KeyUsage = true, true, x509.KeyUsageCertSign
	} else {
		tmpl.DNSNames = []string{host}
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		signer = parent
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer.cert, &key.PublicKey, signer.key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCert{cert, key}
}

func pin(c *testCert) string {
	sum := sha256.Sum256(c.cert.Raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestVerifyPinnedChain(t *testing.T) {
	const host = "grpc.example.test"
	ca, otherCA := issue(t, nil, "ca"), issue(t, nil, "other ca")
	leaf, forged := issue(t, ca, host), issue(t, otherCA, host)

	for _, tc := range []struct {
		name  string
		chain []*testCert
		pin   string
		host  string
		ok    bool
	}{
		{"CA pin with CA in chain", []*testCert{leaf, ca}, pin(ca), host, true},
		{"leaf pin", []*testCert{leaf}, pin(leaf), host, true},
		{"CA pin without CA in chain", []*testCert{leaf}, pin(ca), host, false},
		{"certificate issued for another host", []*testCert{leaf, ca}, pin(ca), "evil.example.test", false},
		// The CA certificate is public, so an attacker can append it.
		{"forged leaf with the real CA appended", []*testCert{forged, ca}, pin(ca), host, false},
		{"real leaf appended to a forged one", []*testCert{forged, leaf}, pin(leaf), host, false},
		{"unrelated chain", []*testCert{forged, otherCA}, pin(ca), host, false},
		{"no certificate", nil, pin(ca), host, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw [][]byte
			for _, c := range tc.chain {
				raw = append(raw, c.cert.Raw)
			}
			if err := verifyPinnedChain(raw, tc.pin, tc.host); (err == nil) != tc.ok {
				t.Fatalf("verifyPinnedChain() = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

// Default gRPC servers close connections that ping more often than every 5m.
func TestKeepaliveRespectsServerMinimum(t *testing.T) {
	if controlKeepalive.Time <= 5*time.Minute || controlKeepalive.PermitWithoutStream {
		t.Fatalf("keepalive %+v would be rejected with too_many_pings", controlKeepalive)
	}
}
