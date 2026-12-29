package rpcauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"

	"google.golang.org/grpc/credentials"
)

type clientCreds struct {
	token      string
	requireTLS bool
}

// ClientCreds returns per-RPC credentials that attach "authorization: Bearer <token>" to every
// call. With requireTLS the credentials refuse to be sent over a plaintext connection (gRPC
// enforces this through RequireTransportSecurity); pass false only for explicit --insecure use.
func ClientCreds(token string, requireTLS bool) credentials.PerRPCCredentials {
	return clientCreds{token: token, requireTLS: requireTLS}
}

func (c clientCreds) GetRequestMetadata(ctx context.Context, uri ...string) (map[string]string, error) {
	return map[string]string{MetadataKey: Scheme + c.token}, nil
}

func (c clientCreds) RequireTransportSecurity() bool { return c.requireTLS }

// ClientTLS builds a TLS 1.2+ client configuration. caFile is a PEM bundle to trust instead of
// the system roots (a private CA); "" means the system roots. serverName, when non-empty,
// overrides the name verified against the server certificate.
func ClientTLS(caFile, serverName string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: serverName}
	if caFile == "" {
		return cfg, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("rpcauth: reading CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("rpcauth: no certificates found in CA file " + caFile)
	}
	cfg.RootCAs = pool
	return cfg, nil
}
