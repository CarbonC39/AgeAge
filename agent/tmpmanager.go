package agent

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"ageage/llm"
)

// TmpManager tracks agent-owned temporary files and garbage-collects them
// after each run. Files live under <config-dir>/data/tmp/ (or the workdir for
// an in-memory configuration without a config directory).
type TmpManager struct {
	mu     sync.Mutex
	readMu sync.Mutex
	cache  map[string]cachedRead
	dir    string   // base directory, created lazily
	files  []string // absolute paths of live managed files
}

func newTmpManager(workspace string) *TmpManager {
	return &TmpManager{dir: filepath.Join(workspace, "data", "tmp")}
}

// NewFile creates an empty managed tmp file with the given suffix (e.g. ".md").
// The caller is responsible for writing content to the returned path.
func (t *TmpManager) NewFile(suffix string) (string, error) {
	return t.newFile(t.dir, suffix)
}

// NewStagedFile reserves a private, uniquely named incoming file and tracks it
// with converter output, so both GC and ClearAll reclaim attachments.
func (t *TmpManager) NewStagedFile(name string) (string, error) {
	return t.newFile(t.StagingDir(), "-"+sanitizeAttachmentName(name))
}

func (t *TmpManager) newFile(dir, suffix string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("tmpmanager: mkdir: %w", err)
	}

	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("att-%x%s", token, suffix)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", fmt.Errorf("tmpmanager: create: %w", err)
	}
	f.Close()

	t.files = append(t.files, f.Name())
	return f.Name(), nil
}

// Remove releases a failed or no longer needed attachment immediately.
func (t *TmpManager) Remove(path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, p := range t.files {
		if p == path {
			if err := os.Remove(path); err == nil || os.IsNotExist(err) {
				t.files = append(t.files[:i], t.files[i+1:]...)
			}
			return
		}
	}
}

// GC removes managed files whose paths do not appear anywhere in the current
// message history. Call this after each Run() to keep the tmp dir clean.
func (t *TmpManager) GC(messages []llm.Message) {
	t.mu.Lock()
	defer t.mu.Unlock()

	// Build a combined text blob of all message content to scan for live paths.
	var all strings.Builder
	for _, m := range messages {
		all.WriteString(m.TextContent())
		for _, p := range m.Parts {
			if p.Type == "image_url" && p.ImageURL != nil {
				all.WriteString(p.ImageURL.URL)
			}
		}
	}
	corpus := all.String()

	var live []string
	for _, path := range t.files {
		if strings.Contains(corpus, path) || strings.Contains(corpus, t.Reference(path)) {
			live = append(live, path)
			continue
		}
		// Keep the path if deletion fails (e.g. permission error, in-use) so
		// GC retries it next time rather than silently orphaning the file.
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			live = append(live, path)
		}
	}
	t.files = live
}

// ClearAll removes every managed tmp file unconditionally.
// Call from ClearHistory().
func (t *TmpManager) ClearAll() {
	t.readMu.Lock()
	defer t.readMu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, path := range t.files {
		os.Remove(path) //nolint:errcheck
	}
	t.files = nil
	t.cache = nil
}

// StagingDir returns the directory where copy-on-attach file copies are stored.
// Callers must ensure the directory exists before writing to it.
func (t *TmpManager) StagingDir() string {
	return filepath.Join(t.dir, "staged")
}
