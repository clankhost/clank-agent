package grpcclient

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
)

// controlKeepalive detects control connections that were dropped without a
// reset. On Linux grpc-go also applies Timeout as TCP_USER_TIMEOUT, so an
// unacknowledged heartbeat (sent every 30s) closes the connection after 20s.
// The ping covers other platforms. Its interval must stay above 5 minutes:
// gRPC servers with default settings, like the control plane, answer more
// frequent pings with GOAWAY "too_many_pings".
var controlKeepalive = keepalive.ClientParameters{
	Time:    6 * time.Minute,
	Timeout: 20 * time.Second,
}

// Dial connects to the gRPC endpoint with the given transport credentials.
func Dial(endpoint string, creds credentials.TransportCredentials) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient(endpoint,
		grpc.WithTransportCredentials(creds),
		grpc.WithKeepaliveParams(controlKeepalive),
	)
	if err != nil {
		return nil, fmt.Errorf("connecting to %s: %w", endpoint, err)
	}
	return conn, nil
}

// DialEnrollment connects to the gRPC endpoint for enrollment. If
// caFingerprint is provided (format "sha256:<hex>"), the server's certificate
// chain is verified against it — preventing MITM during the enrollment window
// when the agent has no CA cert yet. See verifyPinnedChain.
//
// If caFingerprint is empty, falls back to InsecureSkipVerify (backward compat).
func DialEnrollment(endpoint, caFingerprint string) (*grpc.ClientConn, error) {
	tlsCfg := &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // Enrollment: we verify fingerprint below if provided.
	}

	if caFingerprint != "" {
		host := endpointHost(endpoint)
		tlsCfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			return verifyPinnedChain(rawCerts, caFingerprint, host)
		}
	}

	creds := credentials.NewTLS(tlsCfg)
	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, fmt.Errorf("connecting to %s: %w", endpoint, err)
	}
	return conn, nil
}

// verifyPinnedChain checks the certificates presented by a server against a
// pinned "sha256:<hex>" fingerprint. The pin normally names the control plane's
// CA: the CA must then be part of the presented chain, and the server's own
// certificate must be issued by it for host. A pin on the server certificate
// itself is accepted as is.
func verifyPinnedChain(rawCerts [][]byte, fingerprint, host string) error {
	if len(rawCerts) == 0 {
		return fmt.Errorf("server presented no certificate")
	}
	expected := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(fingerprint)), "sha256:")

	var pinned *x509.Certificate
	certs := make([]*x509.Certificate, 0, len(rawCerts))
	presented := make([]string, 0, len(rawCerts))
	for i, raw := range rawCerts {
		digest := sha256.Sum256(raw)
		actual := hex.EncodeToString(digest[:])
		if i == 0 && actual == expected {
			return nil
		}
		cert, err := x509.ParseCertificate(raw)
		if err != nil {
			return fmt.Errorf("parsing server certificate: %w", err)
		}
		if actual == expected {
			pinned = cert
		}
		certs = append(certs, cert)
		presented = append(presented, "sha256:"+actual)
	}
	if pinned == nil {
		return fmt.Errorf(
			"server certificate fingerprint mismatch:\n  expected:  sha256:%s\n  presented: %s\n"+
				"If the expected fingerprint is the control plane's CA, the server must include the CA certificate in its TLS chain",
			expected, strings.Join(presented, ", "),
		)
	}

	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(pinned)
	for _, cert := range certs[1:] {
		intermediates.AddCert(cert)
	}
	if _, err := certs[0].Verify(x509.VerifyOptions{
		DNSName:       host,
		Roots:         roots,
		Intermediates: intermediates,
	}); err != nil {
		return fmt.Errorf("server certificate is not valid under the pinned CA: %w", err)
	}
	return nil
}

// endpointHost returns the host of a "host:port" endpoint.
func endpointHost(endpoint string) string {
	if host, _, err := net.SplitHostPort(endpoint); err == nil {
		return host
	}
	return endpoint
}

// tunnelTarget ensures the endpoint has a port (default 443 for TLS).
func tunnelTarget(endpoint string) string {
	if !strings.Contains(endpoint, ":") {
		return endpoint + ":443"
	}
	return endpoint
}

// tunnelHost extracts the hostname (without port) from an endpoint string.
func tunnelHost(endpoint string) string {
	if idx := strings.Index(endpoint, ":"); idx > 0 {
		return endpoint[:idx]
	}
	return endpoint
}

// DialTunnelWithAuth connects via standard TLS with a JWT bearer token
// injected into every RPC call. Used by tunnel-mode agents for the
// control connection (no mTLS, Cloudflare terminates TLS).
func DialTunnelWithAuth(endpoint, authToken string) (*grpc.ClientConn, error) {
	target := tunnelTarget(endpoint)
	host := tunnelHost(endpoint)
	creds := credentials.NewTLS(&tls.Config{ServerName: host})
	conn, err := grpc.NewClient(
		"dns:///"+target,
		grpc.WithTransportCredentials(creds),
		grpc.WithAuthority(host),
		grpc.WithKeepaliveParams(controlKeepalive),
		grpc.WithPerRPCCredentials(&jwtCredentials{token: authToken}),
	)
	if err != nil {
		return nil, fmt.Errorf("connecting to %s: %w", target, err)
	}
	return conn, nil
}

// jwtCredentials implements grpc.PerRPCCredentials to inject a JWT bearer
// token into the "authorization" metadata of every RPC call.
type jwtCredentials struct {
	token string
}

func (j *jwtCredentials) GetRequestMetadata(_ context.Context, _ ...string) (map[string]string, error) {
	return map[string]string{
		"authorization": "Bearer " + j.token,
	}, nil
}

func (j *jwtCredentials) RequireTransportSecurity() bool {
	return true
}
