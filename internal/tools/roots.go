package tools

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ageage/internal/policy"
)

type RootOptions struct {
	RO, RW           []string
	WorkDir, HomeDir string
	ConfigDir        string
	ProtectedPaths   []string
}

type rootGrant struct {
	path  string
	root  *os.Root
	file  bool
	write bool
}

type RootSet struct {
	grants                      []rootGrant
	workDir, homeDir, configDir string
	protected                   []string
	mtime                       MtimeTracker
	writeMu                     sync.Mutex
}

func NewRootSet(options RootOptions) (*RootSet, error) {
	if options.WorkDir == "" {
		var err error
		options.WorkDir, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	if options.HomeDir == "" {
		options.HomeDir, _ = os.UserHomeDir()
	}
	workDir, err := filepath.Abs(options.WorkDir)
	if err != nil {
		return nil, err
	}
	roots := &RootSet{workDir: workDir, homeDir: options.HomeDir}
	if options.ConfigDir != "" {
		roots.configDir = roots.absolute(options.ConfigDir)
		resolved, err := resolveExisting(roots.configDir)
		if err != nil {
			return nil, err
		}
		if resolved != roots.configDir {
			roots.protected = append(roots.protected, roots.configDir)
			roots.configDir = resolved
		}
	}
	for _, path := range options.ProtectedPaths {
		path = roots.absolute(path)
		resolved, err := resolveExisting(path)
		if err != nil {
			return nil, err
		}
		roots.protected = append(roots.protected, path)
		if resolved != path {
			roots.protected = append(roots.protected, resolved)
		}
	}
	for _, group := range []struct {
		paths []string
		write bool
	}{{options.RO, false}, {options.RW, true}} {
		for _, path := range group.paths {
			if err := roots.addGrant(path, group.write); err != nil {
				return nil, errors.Join(err, roots.Close())
			}
		}
	}
	return roots, nil
}

func (r *RootSet) addGrant(path string, write bool) error {
	path = r.absolute(path)
	if policy.IsGitPath(path) {
		return fail(policy.PermissionDenied, "A protected path cannot be granted.")
	}
	resolved, err := resolveExisting(path)
	if err != nil {
		return err
	}
	base := resolved
	info, err := os.Stat(resolved)
	file := resolved == filepath.Join(r.configDir, "config.toml") && r.configDir != ""
	switch {
	case err == nil && info.Mode().IsRegular():
		file = true
	case err == nil && info.IsDir():
		if file {
			return fail(policy.InvalidArgs, "The config file grant must name a regular file.")
		}
	case !file || !errors.Is(err, os.ErrNotExist):
		if err != nil {
			return err
		}
		return fail(policy.InvalidArgs, "A filesystem grant must name a directory or regular file.")
	}
	grant := rootGrant{path: resolved, file: file, write: write}
	if err := r.checkPath(resolved, &grant, write); err != nil {
		return err
	}
	if file && info != nil {
		if err := checkProtectedFile(info, r.protected); err != nil {
			return err
		}
	}
	if file {
		base = filepath.Dir(resolved)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	grant.root = root
	r.grants = append(r.grants, grant)
	return nil
}

func (r *RootSet) Close() error {
	var err error
	for _, grant := range r.grants {
		err = errors.Join(err, grant.root.Close())
	}
	return err
}

func (r *RootSet) absolute(path string) string {
	if path == "~" && r.homeDir != "" {
		path = r.homeDir
	} else if rest, ok := strings.CutPrefix(path, "~/"); ok && r.homeDir != "" {
		path = filepath.Join(r.homeDir, rest)
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.workDir, path)
	}
	return filepath.Clean(path)
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveExisting(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return "", fail(policy.PermissionDenied, "Cannot resolve a filesystem link.")
	}
	resolved, err = resolveExisting(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(path)), nil
}

func (r *RootSet) grantFor(path string) *rootGrant {
	var best *rootGrant
	for i := range r.grants {
		grant := &r.grants[i]
		if (grant.file && grant.path != path) || !within(grant.path, path) {
			continue
		}
		if best == nil || len(grant.path) > len(best.path) || (grant.path == best.path && !grant.write) {
			best = grant
		}
	}
	return best
}

func (r *RootSet) checkPath(path string, grant *rootGrant, write bool) error {
	if grant == nil || policy.IsGitPath(path) || (write && !grant.write) {
		return fail(policy.PermissionDenied, "Path is outside the permitted filesystem grants or is protected.")
	}
	for _, protected := range r.protected {
		if policy.WithinProtectedPath(protected, path) {
			return fail(policy.PermissionDenied, "Access to the protected path is denied.")
		}
	}
	if r.configDir != "" && policy.WithinProtectedPath(r.configDir, path) &&
		(!grant.file || path != filepath.Join(r.configDir, "config.toml")) {
		return fail(policy.PermissionDenied, "The config file requires an explicit file grant.")
	}
	return nil
}

func (r *RootSet) resolve(path string, write bool) (string, *rootGrant, error) {
	if r == nil {
		return "", nil, fail(policy.PermissionDenied, "Filesystem grants are unavailable.")
	}
	if path == "" || strings.ContainsRune(path, 0) {
		return "", nil, fail(policy.InvalidArgs, "A nonempty filesystem path is required.")
	}
	if policy.IsGitPath(path) {
		return "", nil, fail(policy.PermissionDenied, "Access to the protected path is denied.")
	}
	path = r.absolute(path)
	grant := r.grantFor(path)
	if err := r.checkPath(path, grant, write); err != nil {
		return "", nil, err
	}
	canonical, err := resolveExisting(path)
	if err != nil {
		return "", nil, err
	}
	grant = r.grantFor(canonical)
	if err := r.checkPath(canonical, grant, write); err != nil {
		return "", nil, err
	}
	return canonical, grant, nil
}

type rootedPath struct {
	root       *os.Root
	name, path string
	protected  []string
}

func (r *RootSet) file(path string, write bool) (rootedPath, error) {
	path, grant, err := r.resolve(path, write)
	if err != nil {
		return rootedPath{}, err
	}
	parent := filepath.Dir(path)
	relative, err := filepath.Rel(grant.root.Name(), parent)
	if err != nil || !within(grant.root.Name(), parent) {
		return rootedPath{}, fail(policy.PermissionDenied, "The path must name a file within the grant.")
	}
	root, err := grant.root.OpenRoot(relative)
	if err != nil {
		return rootedPath{}, err
	}
	rootInfo, rootErr := root.Stat(".")
	hostInfo, hostErr := os.Stat(parent)
	canonical, resolveErr := filepath.EvalSymlinks(parent)
	if rootErr != nil || hostErr != nil || resolveErr != nil || canonical != parent || !os.SameFile(rootInfo, hostInfo) {
		root.Close()
		return rootedPath{}, fail(policy.PermissionDenied, "The parent directory changed while opening the path.")
	}
	return rootedPath{root: root, name: filepath.Base(path), path: path, protected: r.protected}, nil
}

func (p rootedPath) stat() (os.FileInfo, error) {
	info, err := p.root.Lstat(p.name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fail(policy.PermissionDenied, "The requested path must be a regular file.")
	}
	if err := checkProtectedFile(info, p.protected); err != nil {
		return nil, err
	}
	return info, nil
}

// A hard link to a protected instance file can have any basename.
func checkProtectedFile(info os.FileInfo, protected []string) error {
	for _, path := range protected {
		target, err := os.Stat(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect protected file: %w", err)
		}
		if err == nil && os.SameFile(info, target) {
			return fail(policy.PermissionDenied, "The file aliases a protected instance file.")
		}
	}
	return nil
}

func (p rootedPath) open() (*os.File, os.FileInfo, error) {
	before, err := p.stat()
	if err != nil {
		return nil, nil, err
	}
	// Nonblocking open prevents a concurrently substituted FIFO from hanging.
	file, err := p.root.OpenFile(p.name, readOnlyOpenFlags, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		file.Close()
		return nil, nil, fail(policy.PermissionDenied, "The requested file changed while opening it.")
	}
	return file, info, nil
}

func (r *RootSet) Open(path string) (*os.File, os.FileInfo, error) {
	p, err := r.file(path, false)
	if err != nil {
		return nil, nil, err
	}
	defer p.root.Close()
	return p.open()
}

func (p rootedPath) write(data string, before os.FileInfo) (time.Time, error) {
	temp := ".ageage-write-" + rand.Text()
	f, err := p.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return time.Time{}, err
	}
	defer p.root.Remove(temp)
	_, err = io.WriteString(f, data)
	if err == nil && before != nil {
		err = f.Chmod(before.Mode().Perm())
	}
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return time.Time{}, err
	}
	current, err := p.stat()
	switch {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return time.Time{}, err
	case (before == nil) != (current == nil):
		return time.Time{}, changedFile(p.path)
	case before != nil && (!os.SameFile(before, current) || !before.ModTime().Equal(current.ModTime()) || before.Size() != current.Size()):
		return time.Time{}, changedFile(p.path)
	}
	info, err := p.root.Stat(temp)
	if err != nil {
		return time.Time{}, err
	}
	if err := p.root.Rename(temp, p.name); err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}

type mtimeKey struct{ session, path string }

type MtimeTracker struct {
	mu    sync.RWMutex
	reads map[mtimeKey]time.Time
}

func (t *MtimeTracker) RecordRead(sessionID, path string, modTime time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.reads == nil {
		t.reads = make(map[mtimeKey]time.Time)
	}
	t.reads[mtimeKey{sessionID, path}] = modTime
}

func (t *MtimeTracker) Forget(sessionID, path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.reads, mtimeKey{sessionID, path})
}

func (t *MtimeTracker) CheckUnchanged(sessionID, path string, currentModTime time.Time) error {
	t.mu.RLock()
	previous, ok := t.reads[mtimeKey{sessionID, path}]
	t.mu.RUnlock()
	if ok && !previous.Equal(currentModTime) {
		return changedFile(path)
	}
	return nil
}

func changedFile(path string) error {
	return &policy.ErrorEnvelope{
		Category: policy.Conflict, Retryable: true,
		Message: fmt.Sprintf("File %q changed since it was read.", path),
		Hint:    "Read the current file before trying again.",
	}
}

// OpenLocalAttachment opens a file explicitly selected by a local control client.
func (r *RootSet) OpenLocalAttachment(path string) (*os.File, os.FileInfo, error) {
	if !filepath.IsAbs(path) || policy.IsGitPath(path) {
		return nil, nil, fail(policy.PermissionDenied, "Protected paths cannot be attached.")
	}
	canonical, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return nil, nil, err
	}
	canonical = filepath.Join(canonical, filepath.Base(path))
	if policy.IsGitPath(canonical) || (r.configDir != "" && policy.WithinProtectedPath(r.configDir, canonical)) {
		return nil, nil, fail(policy.PermissionDenied, "Protected paths cannot be attached.")
	}
	for _, protected := range r.protected {
		if policy.WithinProtectedPath(protected, canonical) {
			return nil, nil, fail(policy.PermissionDenied, "Protected paths cannot be attached.")
		}
	}
	root, err := os.OpenRoot(filepath.Dir(canonical))
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	return (rootedPath{root: root, name: filepath.Base(canonical), path: canonical, protected: r.protected}).open()
}
