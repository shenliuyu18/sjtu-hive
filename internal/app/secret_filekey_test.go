//go:build !windows

package app

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestFileSecretKeyCreatesWhenAbsentAndNoSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret.key")
	key, err := loadOrCreateFileSecretKey(path, func() bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if len(key) != 32 {
		t.Fatalf("key length = %d", len(key))
	}
	again, err := loadOrCreateFileSecretKey(path, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(key, again) {
		t.Fatal("existing key must be reused, not regenerated")
	}
}

func TestFileSecretKeyMissingWithSealedSecretsRefusesToRegenerate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.key")
	if _, err := loadOrCreateFileSecretKey(path, func() bool { return true }); err == nil {
		t.Fatal("missing key with existing .bin secrets must error")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("no new key may be created over existing credentials")
	}
}

func TestFileSecretKeyCorruptFilePreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret.key")
	original := []byte("short")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateFileSecretKey(path, func() bool { return false }); err == nil {
		t.Fatal("corrupt key must error")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, original) {
		t.Fatal("corrupt key file must be preserved untouched")
	}
}
