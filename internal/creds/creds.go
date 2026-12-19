// Package creds manages an instance's encrypted credential vault.
package creds

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
)

const keySize = 32

var ErrMissingKey = errors.New("master key is missing for the existing credential vault")

var credentialName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// EnsureKey loads an existing key or creates one for an instance without a vault.
func EnsureKey(keyPath, vaultPath string) ([]byte, error) {
	key, err := readKey(keyPath)
	if !errors.Is(err, os.ErrNotExist) {
		return key, err
	}
	if _, err := os.Lstat(vaultPath); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return nil, err
		}
		key, err := readKey(keyPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrMissingKey
		}
		return key, err
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return readKey(keyPath)
	}
	if err != nil {
		return nil, err
	}
	key = make([]byte, keySize)
	_, err = rand.Read(key)
	if err == nil {
		_, err = f.Write(key)
	}
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		// Preserve the creation marker so a failed write cannot silently replace a key.
		return nil, fmt.Errorf("persist master key: %w", err)
	}
	syncParent(keyPath)
	return key, nil
}

func readKey(path string) ([]byte, error) {
	deadline := time.Now().Add(time.Second)
	for {
		f, err := openPrivate(path)
		if err != nil {
			return nil, err
		}
		key, err := io.ReadAll(io.LimitReader(f, keySize+1))
		if err := errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
		if len(key) == keySize {
			return key, nil
		}
		if len(key) > keySize || time.Now().After(deadline) {
			return nil, errors.New("invalid master key length")
		}
		// A concurrent O_EXCL creator may still be writing the key.
		time.Sleep(5 * time.Millisecond)
	}
}

func openPrivate(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, fmt.Errorf("%q must be a regular file with permissions 0600", path)
	}
	f, err := openPrivateFile(path)
	if err != nil {
		return nil, err
	}
	actual, err := f.Stat()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if !os.SameFile(info, actual) || actual.Mode().Perm() != 0600 || !privateFileOwned(actual) {
		return nil, errors.Join(fmt.Errorf("%q changed while opening", path), f.Close())
	}
	return f, nil
}

type Vault struct {
	mu     sync.RWMutex
	path   string
	aead   cipher.AEAD
	values map[string]Entry
}

type diskVault struct {
	Version    int    `toml:"version"`
	Ciphertext string `toml:"ciphertext"`
}

type Metadata struct {
	Description  string    `toml:"description"`
	AllowedTools []string  `toml:"allowed_tools"`
	AllowedHosts []string  `toml:"allowed_hosts"`
	UpdatedAt    time.Time `toml:"updated_at"`
}
type Entry struct {
	Value string `toml:"value"`
	Metadata
}

const vaultAAD = "ageage credential vault v1"

func Open(keyPath, vaultPath string) (*Vault, error) {
	key, err := EnsureKey(keyPath, vaultPath)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	clear(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	v := &Vault{path: vaultPath, aead: aead, values: make(map[string]Entry)}
	if err := v.load(); err != nil {
		return nil, err
	}
	return v, nil
}

func (v *Vault) load() error {
	f, err := openPrivate(v.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	var disk diskVault
	meta, err := toml.NewDecoder(f).Decode(&disk)
	if err != nil || len(meta.Undecoded()) != 0 || (disk.Version != 1 && disk.Version != 2) {
		return errors.New("invalid credential vault format or version")
	}
	sealed, err := base64.StdEncoding.DecodeString(disk.Ciphertext)
	if err != nil {
		return errors.New("invalid credential vault ciphertext")
	}
	plain, err := v.aead.Open(nil, nil, sealed, []byte(vaultAAD))
	if err != nil {
		return errors.New("authenticate credential vault with master key")
	}
	defer clear(plain)
	if disk.Version == 1 {
		old := make(map[string]string)
		if _, err := toml.NewDecoder(bytes.NewReader(plain)).Decode(&old); err != nil {
			return errors.New("invalid encrypted credential data")
		}
		for name, value := range old {
			v.values[name] = Entry{Value: value}
		}
	} else if meta, err := toml.NewDecoder(bytes.NewReader(plain)).Decode(&v.values); err != nil || len(meta.Undecoded()) != 0 {
		return errors.New("invalid encrypted credential data")
	}
	for name, entry := range v.values {
		if !credentialName.MatchString(name) || entry.Value == "" {
			return errors.New("invalid encrypted credential entry")
		}
	}
	return nil
}

func (v *Vault) List() []string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return slices.Sorted(maps.Keys(v.values))
}

func (v *Vault) Get(name string) (string, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	value, found := v.values[name]
	return value.Value, found
}

func (v *Vault) Metadata(name string) (Metadata, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	entry, ok := v.values[name]
	meta := entry.Metadata
	meta.AllowedTools = slices.Clone(meta.AllowedTools)
	meta.AllowedHosts = slices.Clone(meta.AllowedHosts)
	return meta, ok
}

func (v *Vault) Set(name, value string) error {
	meta, _ := v.Metadata(name)
	return v.SetWithMetadata(name, value, meta)
}

func (v *Vault) SetWithMetadata(name, value string, meta Metadata) error {
	if !credentialName.MatchString(name) {
		return errors.New("invalid credential name")
	}
	if value == "" {
		return errors.New("credential value is empty")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	next := maps.Clone(v.values)
	meta.UpdatedAt = time.Now().UTC()
	meta.AllowedTools = slices.Clone(meta.AllowedTools)
	meta.AllowedHosts = slices.Clone(meta.AllowedHosts)
	next[name] = Entry{Value: value, Metadata: meta}
	return v.save(next)
}

func (v *Vault) Remove(name string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, exists := v.values[name]; !exists {
		return os.ErrNotExist
	}
	next := maps.Clone(v.values)
	delete(next, name)
	return v.save(next)
}

func (v *Vault) save(next map[string]Entry) error {
	plain, err := toml.Marshal(next)
	if err != nil {
		return errors.New("encode credential vault")
	}
	defer clear(plain)
	sealed := v.aead.Seal(nil, nil, plain, []byte(vaultAAD))
	disk := diskVault{Version: 2, Ciphertext: base64.StdEncoding.EncodeToString(sealed)}
	temp, err := os.CreateTemp(filepath.Dir(v.path), ".credentials-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	err = toml.NewEncoder(temp).Encode(disk)
	if err == nil {
		err = temp.Sync()
	}
	if err := errors.Join(err, temp.Close()); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), v.path); err != nil {
		return err
	}
	// Rename commits the update. Keep memory aligned with the published file.
	syncParent(v.path)
	v.values = next
	return nil
}

func syncParent(path string) {
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
}

func (v *Vault) Scrub(text string) string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	values := make([]string, 0, len(v.values))
	for _, entry := range v.values {
		values = append(values, entry.Value)
	}
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	replacements := make([]string, 0, len(values)*2)
	for _, value := range values {
		replacements = append(replacements, value, "[REDACTED]")
	}
	return strings.NewReplacer(replacements...).Replace(text)
}
