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
)

func TestClientCreds(t *testing.T) {
	c := ClientCreds("s3cret", true)
	md, err := c.GetRequestMetadata(context.Background(), "https://x")
	if err != nil || md[MetadataKey] != "Bearer s3cret" || len(md) != 1 {
		t.Fatalf("md=%v err=%v", md, err)
	}
	if !c.RequireTransportSecurity() {
		t.Error("requireTLS=true must require transport security")
	}
	if ClientCreds("x", false).RequireTransportSecurity() {
		t.Error("requireTLS=false must not require transport security")
	}
}

func TestClientTLS(t *testing.T) {
	cfg, err := ClientTLS("", "name.example")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RootCAs != nil || cfg.ServerName != "name.example" || cfg.MinVersion < tls.VersionTLS12 {
		t.Errorf("system roots config: %+v", cfg)
	}

	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	cfg, err = ClientTLS(ca, "")
	if err != nil || cfg.RootCAs == nil || len(cfg.RootCAs.Subjects()) != 1 {
		t.Fatalf("custom CA: %+v %v", cfg, err)
	}

	bad := filepath.Join(dir, "bad.pem")
	os.WriteFile(bad, []byte("not pem"), 0o600)
	if _, err := ClientTLS(bad, ""); err == nil {
		t.Error("garbage CA file accepted")
	}
	if _, err := ClientTLS(filepath.Join(dir, "missing.pem"), ""); err == nil {
		t.Error("missing CA file accepted")
	}
}
