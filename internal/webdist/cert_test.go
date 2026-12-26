//go:build !js

package webdist

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The certificate is made once, and remade only for a new host or near expiry.
func TestLoadOrCreateCert(t *testing.T) {
	dir := t.TempDir()
	cert, err := LoadOrCreateCert(dir, []string{"192.168.1.20", "party.local"})
	if err != nil {
		t.Fatal(err)
	}
	leaf := cert.Leaf
	if leaf == nil {
		t.Fatal("no parsed leaf on the certificate")
	}
	for _, host := range []string{"192.168.1.20", "127.0.0.1", "::1", "party.local", "localhost"} {
		if err := leaf.VerifyHostname(host); err != nil {
			t.Error(err)
		}
	}
	if info, err := os.Stat(filepath.Join(dir, keyFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v, mode %v; want 0600", err, info.Mode())
	}

	again, err := LoadOrCreateCert(dir, []string{"192.168.1.20"})
	if err != nil {
		t.Fatal(err)
	}
	if !again.Leaf.Equal(leaf) {
		t.Fatal("a second load remade the certificate")
	}

	moved, err := LoadOrCreateCert(dir, []string{"10.0.0.7"})
	if err != nil {
		t.Fatal(err)
	}
	if moved.Leaf.Equal(leaf) {
		t.Fatal("a new host did not remake the certificate")
	}
	if !certCovers(moved.Leaf, []string{"10.0.0.7", "localhost"}, time.Now()) {
		t.Fatal("the remade certificate does not name the new host")
	}

	stale := &x509.Certificate{NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(certRenewWithin / 2), DNSNames: []string{"localhost"}}
	if certCovers(stale, []string{"localhost"}, time.Now()) {
		t.Fatal("a certificate about to expire was accepted")
	}
}
