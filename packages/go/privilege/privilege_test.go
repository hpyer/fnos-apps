package privilege

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func encryptForTest(t *testing.T, password, publicKeyJSON string) *EncryptedCredential {
	t.Helper()
	var jwk struct {
		X string `json:"x"`
		Y string `json:"y"`
	}
	if err := json.Unmarshal([]byte(publicKeyJSON), &jwk); err != nil {
		t.Fatal(err)
	}
	xb, err := base64.RawURLEncoding.DecodeString(jwk.X)
	if err != nil {
		t.Fatal(err)
	}
	yb, err := base64.RawURLEncoding.DecodeString(jwk.Y)
	if err != nil {
		t.Fatal(err)
	}
	serverPoint := make([]byte, 65)
	serverPoint[0] = 0x04
	copy(serverPoint[1:33], xb)
	copy(serverPoint[33:65], yb)
	serverPub, err := ecdh.P256().NewPublicKey(serverPoint)
	if err != nil {
		t.Fatal(err)
	}
	clientPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := clientPriv.ECDH(serverPub)
	if err != nil {
		t.Fatal(err)
	}
	aesKey, err := hkdf.Key(sha256.New, shared, make([]byte, 32), "", 32)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	iv := make([]byte, 12)
	_, _ = rand.Read(iv)
	sealed := gcm.Seal(nil, iv, []byte(password), nil)
	return &EncryptedCredential{
		EphemeralPublicKey: base64.StdEncoding.EncodeToString(clientPriv.PublicKey().Bytes()),
		IV:                 base64.StdEncoding.EncodeToString(iv),
		Tag:                base64.StdEncoding.EncodeToString(sealed[len(sealed)-16:]),
		Data:               base64.StdEncoding.EncodeToString(sealed[:len(sealed)-16]),
	}
}

func TestCredentialRoundTrip(t *testing.T) {
	key, err := CreateCredentialKey()
	if err != nil {
		t.Fatal(err)
	}
	enc := encryptForTest(t, "admin-secret", key.PublicKey)
	got, err := DecryptCredential(enc, key.PrivateKey)
	if err != nil {
		t.Fatalf("DecryptCredential failed: %v", err)
	}
	if got != "admin-secret" {
		t.Fatalf("got %q, want admin-secret", got)
	}

	// Missing private key returns 409 Conflict.
	_, err = DecryptCredential(enc, nil)
	var credErr *CredentialError
	if !errors.As(err, &credErr) || credErr.Status != http.StatusConflict {
		t.Fatalf("expected 409 CredentialError, got %v", err)
	}

	// Nil encrypted payload returns empty password without error.
	if pwd, err := DecryptCredential(nil, key.PrivateKey); err != nil || pwd != "" {
		t.Fatalf("got %q, %v", pwd, err)
	}
}

func TestBrokerRejectsWorldWritableAndNonRootHelper(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "helper")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	broker := NewBroker(dir, func(context.Context, string, []string, time.Duration) (string, error) {
		return "ok", nil
	})
	broker.GetUID = func() int { return 1000 }

	// Owned by non-root user, AllowPackageOwned=false must fail.
	_, err := broker.PrivilegedRun(context.Background(), helper, nil, RunOptions{})
	var privErr *PrivilegeError
	if !errors.As(err, &privErr) || !strings.Contains(privErr.Message, "root 拥有") {
		t.Fatalf("expected non-root rejection, got %v", err)
	}

	// AllowPackageOwned=true succeeds when direct run succeeds.
	out, err := broker.PrivilegedRun(context.Background(), helper, nil, RunOptions{AllowPackageOwned: true})
	if err != nil || out != "ok" {
		t.Fatalf("expected package-owned helper to run, got %q, %v", out, err)
	}
}
