package rpcauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type fakeStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (f fakeStream) Context() context.Context { return f.ctx }

func ctxWith(auth ...string) context.Context {
	md := metadata.MD{}
	for _, a := range auth {
		md.Append(MetadataKey, a)
	}
	return metadata.NewIncomingContext(context.Background(), md)
}

func TestInterceptorMatrix(t *testing.T) {
	tokens := Tokens{"w-tok": RoleWorker, "s-tok": RoleSubmit, "both": RoleWorker | RoleSubmit}
	unary, stream := ServerInterceptors(tokens)
	methods := map[string]Role{
		CoordinatorPrefix + "Session": RoleWorker,
		JobsPrefix + "Submit":         RoleSubmit,
		JobsPrefix + "Watch":          RoleSubmit,
		BlobsPrefix + "Put":           RoleWorker | RoleSubmit,
		"/other.Service/Method":       RoleWorker | RoleSubmit,
	}
	headers := map[string]struct {
		auth  []string
		roles Role // roles the credential has; -1 = invalid
		bad   codes.Code
	}{
		"none":        {nil, 0, codes.Unauthenticated},
		"wrong":       {[]string{"Bearer nope"}, 0, codes.Unauthenticated},
		"no scheme":   {[]string{"w-tok"}, 0, codes.Unauthenticated},
		"empty":       {[]string{"Bearer "}, 0, codes.Unauthenticated},
		"basic":       {[]string{"Basic w-tok"}, 0, codes.Unauthenticated},
		"worker":      {[]string{"Bearer w-tok"}, RoleWorker, 0},
		"submit":      {[]string{"Bearer s-tok"}, RoleSubmit, 0},
		"both":        {[]string{"Bearer both"}, RoleWorker | RoleSubmit, 0},
		"lowercase":   {[]string{"bearer w-tok"}, RoleWorker, 0},
		"prefix only": {[]string{"Bearer w-to"}, 0, codes.Unauthenticated},
		"extra":       {[]string{"Bearer w-tokx"}, 0, codes.Unauthenticated},
	}
	for hn, h := range headers {
		for m, need := range methods {
			want := codes.OK
			switch {
			case h.roles == 0:
				want = codes.Unauthenticated
			case h.roles&need == 0:
				want = codes.PermissionDenied
			}
			called := false
			_, err := unary(ctxWith(h.auth...), nil, &grpc.UnaryServerInfo{FullMethod: m}, func(ctx context.Context, req any) (any, error) {
				called = true
				return nil, nil
			})
			if status.Code(err) != want || called != (want == codes.OK) {
				t.Errorf("unary %s %s: got %v called=%v want %v", hn, m, err, called, want)
			}
			called = false
			err = stream(nil, fakeStream{ctx: ctxWith(h.auth...)}, &grpc.StreamServerInfo{FullMethod: m}, func(any, grpc.ServerStream) error {
				called = true
				return nil
			})
			if status.Code(err) != want || called != (want == codes.OK) {
				t.Errorf("stream %s %s: got %v called=%v want %v", hn, m, err, called, want)
			}
		}
	}
	// no metadata at all
	if _, err := unary(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: JobsPrefix + "Get"}, nil); status.Code(err) != codes.Unauthenticated {
		t.Fatal(err)
	}
}

func TestSameTokenBothRoles(t *testing.T) {
	// A token configured for both roles via two map entries is not possible (one key), but the
	// union must work when the same string is added with different roles by the caller.
	tk := Tokens{}
	tk["x"] |= RoleWorker
	tk["x"] |= RoleSubmit
	unary, _ := ServerInterceptors(tk)
	for _, m := range []string{CoordinatorPrefix + "Session", JobsPrefix + "Get"} {
		if _, err := unary(ctxWith("Bearer x"), nil, &grpc.UnaryServerInfo{FullMethod: m}, func(context.Context, any) (any, error) { return nil, nil }); err != nil {
			t.Fatalf("%s: %v", m, err)
		}
	}
}

func TestReadTokenFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "tok")
	os.WriteFile(p, []byte("  abc123\n\n"), 0o600)
	if tok, err := ReadTokenFile(p); err != nil || tok != "abc123" {
		t.Fatalf("%q %v", tok, err)
	}
	os.WriteFile(p, []byte(" \n\t"), 0o600)
	if _, err := ReadTokenFile(p); err == nil {
		t.Fatal("empty file must error")
	}
	if _, err := ReadTokenFile(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing file must error")
	}
}

func TestServerTLS(t *testing.T) {
	dir := t.TempDir()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"localhost"}}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	kder, _ := x509.MarshalECPrivateKey(key)
	cf, kf := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	os.WriteFile(cf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600)
	cfg, err := ServerTLS(cf, kf)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinVersion < tls.VersionTLS12 || len(cfg.Certificates) != 1 {
		t.Fatalf("%+v", cfg)
	}
	if _, err := ServerTLS(cf, filepath.Join(dir, "nope")); err == nil {
		t.Fatal("missing key must error")
	}
}
