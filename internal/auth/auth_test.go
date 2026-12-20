package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestFingerprintNilKey(t *testing.T) {
	if got := Fingerprint(nil); got != "" {
		t.Fatalf("nil key should fingerprint to empty, got %q", got)
	}
}

func TestFingerprintRealKey(t *testing.T) {
	// generate a throwaway ed25519 key like a connecting client would have
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	fp := Fingerprint(signer.PublicKey())
	if fp == "" || len(fp) < 8 {
		t.Fatalf("fingerprint looks wrong: %q", fp)
	}
	if IsGuestKey("") {
		t.Fatal("empty key is not a guest key")
	}
	if !IsGuestKey(GuestKeyPrefix + "abc") {
		t.Fatal("guest prefix should be detected")
	}
	if IsGuestKey(fp) {
		t.Fatalf("SSH fingerprint must not be treated as guest key: %q", fp)
	}
}
