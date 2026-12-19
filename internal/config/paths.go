// Package config loads and validates an instance's configuration and extensions.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

type InstancePaths struct {
	Instance                       string
	ConfigDir, DataDir, RuntimeDir string
}

var instanceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// ResolvePaths resolves instance directories. Nonempty overrides are directory paths.
func ResolvePaths(instance, configOverride, dataOverride, runtimeOverride string) (InstancePaths, error) {
	if instance == "" {
		instance = "default"
	}
	if !instanceName.MatchString(instance) {
		return InstancePaths{}, fmt.Errorf("invalid instance name %q", instance)
	}
	dirs := []struct {
		override, env, fallback string
	}{
		{configOverride, "XDG_CONFIG_HOME", ".config"},
		{dataOverride, "XDG_DATA_HOME", filepath.Join(".local", "share")},
		{runtimeOverride, "XDG_RUNTIME_DIR", ""},
	}
	var paths [3]string
	for i, dir := range dirs {
		path := dir.override
		if path == "" {
			base := os.Getenv(dir.env)
			switch {
			case filepath.IsAbs(base):
				path = filepath.Join(base, "ageage", instance)
			case dir.fallback == "":
				path = filepath.Join(runtimeFallback(), instance)
			default:
				home, err := os.UserHomeDir()
				if err != nil {
					return InstancePaths{}, err
				}
				path = filepath.Join(home, dir.fallback, "ageage", instance)
			}
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return InstancePaths{}, err
		}
		paths[i] = abs
	}
	return InstancePaths{Instance: instance, ConfigDir: paths[0], DataDir: paths[1], RuntimeDir: paths[2]}, nil
}

func runtimeFallback() string { return fmt.Sprintf("/tmp/ageage-%d", os.Getuid()) }

func (p InstancePaths) ConfigFile() string { return filepath.Join(p.ConfigDir, "config.toml") }
func (p InstancePaths) CredentialsFile() string {
	return filepath.Join(p.ConfigDir, "credentials.toml")
}
func (p InstancePaths) MasterKeyFile() string { return filepath.Join(p.ConfigDir, "master.key") }
func (p InstancePaths) DBFile() string        { return filepath.Join(p.DataDir, "ageage.db") }
func (p InstancePaths) MemoryFile() string    { return filepath.Join(p.DataDir, "MEMORY.md") }
func (p InstancePaths) StagedDir() string     { return filepath.Join(p.DataDir, "staged") }
func (p InstancePaths) ExtDir() string        { return filepath.Join(p.DataDir, "ext") }
func (p InstancePaths) SocketPath() string    { return filepath.Join(p.RuntimeDir, "daemon.sock") }
func (p InstancePaths) LockPath() string      { return filepath.Join(p.RuntimeDir, "instance.lock") }

func (p InstancePaths) EnsureDirectories() error {
	for _, dir := range []string{p.ConfigDir, p.DataDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return fmt.Errorf("create instance directory: %w", err)
		}
	}
	if parent := filepath.Dir(p.RuntimeDir); parent == runtimeFallback() {
		if err := privateRuntimeDirectory(parent); err != nil {
			return err
		}
	}
	return privateRuntimeDirectory(p.RuntimeDir)
}

func privateRuntimeDirectory(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || !privateDirOwned(info) {
		return fmt.Errorf("runtime directory %q must be owned by the daemon user and be a directory with permissions 0700", dir)
	}
	return nil
}
