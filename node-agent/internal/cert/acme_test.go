package cert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCertManagerReusesValidPEMPair(t *testing.T) {
	const domain = "exit.example.test"
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, tc := range []struct {
		name     string
		host     string
		validFor time.Duration
		pairKey  *ecdsa.PrivateKey
		want     bool
	}{
		{"valid", domain, 90 * 24 * time.Hour, key, true},
		{"renewal due", domain, 7 * 24 * time.Hour, key, false},
		{"different hostname", "another.example.test", 90 * 24 * time.Hour, key, false},
		{"different private key", domain, 90 * 24 * time.Hour, otherKey, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			manager := NewCertManager(domain, "ops@example.test", dir)
			certPath, keyPath := filepath.Join(dir, domain+".crt"), filepath.Join(dir, domain+".key")
			leaf := &x509.Certificate{
				SerialNumber: big.NewInt(1), DNSNames: []string{tc.host},
				NotBefore: now.Add(-time.Hour), NotAfter: now.Add(tc.validFor),
			}
			certDER, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
			if err != nil {
				t.Fatal(err)
			}
			keyDER, err := x509.MarshalPKCS8PrivateKey(tc.pairKey)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := manager.certIsValid(certPath, keyPath); got != tc.want {
				t.Fatalf("reuse existing PEM pair = %t, want %t", got, tc.want)
			}
		})
	}
}
