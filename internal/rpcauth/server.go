package rpcauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Tokens maps a bearer token to the roles it grants.
type Tokens map[string]Role

type tokenEntry struct {
	hash  [sha256.Size]byte
	roles Role
}

// authorizer checks tokens in constant time (SHA-256 of both sides, so neither the token
// contents nor its length decide how long the comparison takes; every entry is compared).
type authorizer struct{ entries []tokenEntry }

func newAuthorizer(t Tokens) *authorizer {
	a := &authorizer{}
	for tok, r := range t {
		if tok == "" {
			continue
		}
		a.entries = append(a.entries, tokenEntry{hash: sha256.Sum256([]byte(tok)), roles: r})
	}
	return a
}

// Authorizer is the exported token checker the web dashboard shares with the gRPC interceptors.
type Authorizer struct{ a *authorizer }

// NewAuthorizer builds an Authorizer for the tokens.
func NewAuthorizer(t Tokens) *Authorizer { return &Authorizer{a: newAuthorizer(t)} }

// Roles returns the union of the roles of every token equal to tok, in constant time (see
// authorizer): 0 when tok is not a known token.
func (z *Authorizer) Roles(tok string) Role { return z.a.roles(tok) }

// BearerToken extracts the token of an "Authorization: Bearer <token>" header value.
func BearerToken(header string) (string, bool) {
	if len(header) > len(Scheme) && strings.EqualFold(header[:len(Scheme)], Scheme) {
		if tok := strings.TrimSpace(header[len(Scheme):]); tok != "" {
			return tok, true
		}
	}
	return "", false
}

// roles returns the union of the roles of every entry matching tok.
func (a *authorizer) roles(tok string) Role {
	h := sha256.Sum256([]byte(tok))
	var got Role
	for _, e := range a.entries {
		if subtle.ConstantTimeCompare(h[:], e.hash[:]) == 1 {
			got |= e.roles
		}
	}
	return got
}

// required returns the roles of which at least one is needed for the method (0 = any role).
func required(method string) Role {
	switch {
	case strings.HasPrefix(method, CoordinatorPrefix):
		return RoleWorker
	case strings.HasPrefix(method, JobsPrefix):
		return RoleSubmit
	case strings.HasPrefix(method, BlobsPrefix):
		return RoleWorker | RoleSubmit
	}
	return RoleWorker | RoleSubmit // unknown services: any valid token
}

func bearer(ctx context.Context) (string, bool) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", false
	}
	for _, v := range md.Get(MetadataKey) {
		if len(v) > len(Scheme) && strings.EqualFold(v[:len(Scheme)], Scheme) {
			return strings.TrimSpace(v[len(Scheme):]), true
		}
	}
	return "", false
}

func (a *authorizer) check(ctx context.Context, method string) error {
	tok, ok := bearer(ctx)
	if !ok || tok == "" {
		return status.Error(codes.Unauthenticated, "missing or malformed authorization token")
	}
	got := a.roles(tok)
	if got == 0 {
		return status.Error(codes.Unauthenticated, "invalid token")
	}
	if got&required(method) == 0 {
		return status.Error(codes.PermissionDenied, "token does not grant access to this service")
	}
	return nil
}

// ServerInterceptors returns unary and stream interceptors enforcing the role table in the package
// doc: missing/invalid token -> UNAUTHENTICATED, valid token without the role -> PERMISSION_DENIED.
func ServerInterceptors(t Tokens) (grpc.UnaryServerInterceptor, grpc.StreamServerInterceptor) {
	a := newAuthorizer(t)
	unary := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		if err := a.check(ctx, info.FullMethod); err != nil {
			return nil, err
		}
		return h(ctx, req)
	}
	stream := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		if err := a.check(ss.Context(), info.FullMethod); err != nil {
			return err
		}
		return h(srv, ss)
	}
	return unary, stream
}

// ServerTLS loads a certificate/key pair into a server tls.Config (TLS 1.2+).
func ServerTLS(certFile, keyFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("rpcauth: load tls keypair: %w", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

// ReadTokenFile reads a token from a file, trimming surrounding whitespace; an empty token is an error.
func ReadTokenFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("rpcauth: read token file: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("rpcauth: token file " + path + " is empty")
	}
	return tok, nil
}
