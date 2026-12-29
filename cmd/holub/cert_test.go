package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCertificateReload(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(serial int64) {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		check(err)
		cert := &x509.Certificate{SerialNumber: big.NewInt(serial), NotAfter: time.Now().Add(time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, cert, cert, key.Public(), key)
		check(err)
		private, err := x509.MarshalPKCS8PrivateKey(key)
		check(err)
		check(os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
		check(os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}), 0o600))
		modified := time.Now().Add(time.Duration(serial) * time.Second)
		check(os.Chtimes(certFile, modified, modified))
	}
	write(1)
	c, err := loadCertificate(certFile, keyFile, slog.New(slog.DiscardHandler))
	check(err)
	serial := func() int64 {
		t.Helper()
		got, err := c.config().GetCertificate(&tls.ClientHelloInfo{})
		check(err)
		return got.Leaf.SerialNumber.Int64()
	}
	if n := serial(); n != 1 {
		t.Errorf("first certificate: %d", n)
	}
	write(2)
	if n := serial(); n != 1 {
		t.Errorf("looked at the files again too soon: %d", n)
	}
	c.checked = time.Time{}
	if n := serial(); n != 2 {
		t.Errorf("after the renewal: %d", n)
	}
	check(os.WriteFile(certFile, []byte("broken"), 0o600))
	c.checked = time.Time{}
	if n := serial(); n != 2 {
		t.Errorf("a broken file replaced the certificate: %d", n)
	}
}
