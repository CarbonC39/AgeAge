package creds

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func vaultPaths(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	return filepath.Join(dir, "master.key"), filepath.Join(dir, "credentials.toml")
}

func TestConcurrentEnsureKey(t *testing.T) {
	keyPath, vaultPath := vaultPaths(t)
	const count = 64
	keys := make(chan []byte, count)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range count {
		wg.Go(func() {
			<-start
			key, err := EnsureKey(keyPath, vaultPath)
			if err != nil {
				t.Error(err)
			}
			keys <- key
		})
	}
	close(start)
	wg.Wait()
	close(keys)
	expected, err := os.ReadFile(keyPath)
	must(t, err)
	for got := range keys {
		if len(got) != keySize || !bytes.Equal(got, expected) {
			t.Fatal("concurrent caller received a different key")
		}
	}
	otherKey, otherVault := vaultPaths(t)
	other, err := EnsureKey(otherKey, otherVault)
	must(t, err)
	if bytes.Equal(other, expected) {
		t.Fatal("different instances share a key")
	}
	mode(t, keyPath)
}

func TestMissingKeyWithExistingVault(t *testing.T) {
	keyPath, vaultPath := vaultPaths(t)
	v, err := Open(keyPath, vaultPath)
	must(t, err)
	must(t, v.Set("api", "token"))
	before, err := os.ReadFile(vaultPath)
	must(t, err)
	must(t, os.Remove(keyPath))
	if _, err := Open(keyPath, vaultPath); !errors.Is(err, ErrMissingKey) {
		t.Fatalf("missing key error = %v", err)
	}
	if _, err := os.Stat(keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a replacement key was created: %v", err)
	}
	after, err := os.ReadFile(vaultPath)
	must(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("vault changed after key loss")
	}
}

func mode(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	must(t, err)
	if got := info.Mode().Perm(); got != 0600 {
		t.Fatalf("%s mode = %o", filepath.Base(path), got)
	}
}

func TestVaultRoundTripAndScrubbing(t *testing.T) {
	keyPath, vaultPath := vaultPaths(t)
	v, err := Open(keyPath, vaultPath)
	must(t, err)
	must(t, v.Set("main.token", "abc-long-secret"))
	must(t, v.Set("a_shorter", "abc"))
	if got := v.Scrub("abc-long-secret and abc"); got != "[REDACTED] and [REDACTED]" {
		t.Fatalf("scrub = %q", got)
	}
	mode(t, vaultPath)
	first, err := os.ReadFile(vaultPath)
	must(t, err)
	if strings.Contains(string(first), "abc-long-secret") || strings.Contains(string(first), "main.token") {
		t.Fatal("vault exposes credential data")
	}
	must(t, v.Set("main.token", "abc-long-secret"))
	second, err := os.ReadFile(vaultPath)
	must(t, err)
	if bytes.Equal(first, second) {
		t.Fatal("writing identical data reused the encryption nonce")
	}
	reopened, err := Open(keyPath, vaultPath)
	must(t, err)
	if !slices.Equal(reopened.List(), []string{"a_shorter", "main.token"}) {
		t.Fatalf("credentials = %v", reopened.List())
	}
	if value, found := reopened.Get("main.token"); !found || value != "abc-long-secret" {
		t.Fatal("credential did not survive reopen")
	}
	must(t, reopened.Remove("main.token"))
	if err := reopened.Remove("missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removing missing credential = %v", err)
	}
	if err := reopened.Set("invalid/name", "value"); err == nil {
		t.Fatal("accepted invalid credential name")
	}
	if err := reopened.Set("valid", ""); err == nil {
		t.Fatal("accepted empty credential")
	}
	reopened, err = Open(keyPath, vaultPath)
	must(t, err)
	if _, found := reopened.Get("main.token"); found {
		t.Fatal("removed credential returned after reopen")
	}
}

func TestFailedPersistKeepsMemory(t *testing.T) {
	keyPath, vaultPath := vaultPaths(t)
	v, err := Open(keyPath, vaultPath)
	must(t, err)
	must(t, v.Set("api", "old"))
	must(t, os.Rename(vaultPath, vaultPath+".saved"))
	must(t, os.Mkdir(vaultPath, 0700))
	if err := v.Set("api", "new"); err == nil {
		t.Fatal("replacement unexpectedly persisted")
	}
	if err := v.Remove("api"); err == nil {
		t.Fatal("removal unexpectedly persisted")
	}
	if value, found := v.Get("api"); !found || value != "old" {
		t.Fatal("failed persistence changed the live value")
	}
	must(t, os.Remove(vaultPath))
	must(t, os.Rename(vaultPath+".saved", vaultPath))
	v, err = Open(keyPath, vaultPath)
	must(t, err)
	if value, found := v.Get("api"); !found || value != "old" {
		t.Fatal("failed persistence changed the saved value")
	}
}

func TestWrongKeyAndFilePermissions(t *testing.T) {
	keyPath, vaultPath := vaultPaths(t)
	v, err := Open(keyPath, vaultPath)
	must(t, err)
	must(t, v.Set("api", "token"))
	must(t, os.Chmod(vaultPath, 0644))
	if _, err := Open(keyPath, vaultPath); err == nil {
		t.Fatal("accepted vault with public permissions")
	}
	must(t, os.Chmod(vaultPath, 0600))
	otherKey, otherVault := vaultPaths(t)
	_, err = EnsureKey(otherKey, otherVault)
	must(t, err)
	if _, err := Open(otherKey, vaultPath); err == nil {
		t.Fatal("accepted another instance's key")
	}
	must(t, os.Chmod(keyPath, 0644))
	if _, err := Open(keyPath, vaultPath); err == nil {
		t.Fatal("accepted key with public permissions")
	}
}

func TestVaultConcurrentWrites(t *testing.T) {
	keyPath, vaultPath := vaultPaths(t)
	v, err := Open(keyPath, vaultPath)
	must(t, err)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			name := fmt.Sprintf("credential-%d", i)
			if err := v.Set(name, name+"-value"); err != nil {
				t.Error(err)
			}
			_ = v.List()
			_ = v.Scrub(name)
		})
	}
	wg.Wait()
	reopened, err := Open(keyPath, vaultPath)
	must(t, err)
	if len(reopened.List()) != 12 {
		t.Fatalf("concurrent updates were lost: %v", reopened.List())
	}
}

func TestVaultRejectsUnknownEncryptedFields(t *testing.T) {
	key, path := vaultPaths(t)
	vault, err := Open(key, path)
	must(t, err)
	plain := []byte("[sample]\nvalue = 'sample-secret'\nunknown = true\n")
	sealed := vault.aead.Seal(nil, nil, plain, []byte(vaultAAD))
	clear(plain)
	raw := fmt.Sprintf("version = 2\nciphertext = %q\n", base64.StdEncoding.EncodeToString(sealed))
	must(t, os.WriteFile(path, []byte(raw), 0600))
	if _, err := Open(key, path); err == nil || !strings.Contains(err.Error(), "invalid encrypted credential data") {
		t.Fatalf("unexpected vault error: %v", err)
	}
}

func TestPrivateFileRejectsSymlink(t *testing.T) {
	path, alias := vaultPaths(t)
	must(t, os.WriteFile(path, []byte("test"), 0600))
	must(t, os.Symlink(path, alias))
	if f, err := openPrivate(alias); err == nil {
		f.Close()
		t.Fatal("opened a symlink as a private file")
	}
}
