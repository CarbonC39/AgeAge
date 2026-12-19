package tools

import (
	"os"
	"path/filepath"
	"testing"

	"ageage/internal/policy"
)

func TestProtectedInstanceFiles(t *testing.T) {
	dir := t.TempDir()
	private := filepath.Join(dir, "instance", "ageage.db")
	writeFixture(t, dir, "instance/ageage.db", "private", 0600)
	writeFixture(t, dir, "fixtures/ageage.db", "sample", 0600)
	if err := os.Link(private, filepath.Join(dir, "fixtures", "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(private, filepath.Join(dir, "fixtures", "link")); err != nil {
		t.Fatal(err)
	}
	options := RootOptions{WorkDir: dir, RW: []string{dir}, ProtectedPaths: []string{private}}
	roots, err := NewRootSet(options)
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close()
	read := NewFileRead(FileReadOptions{Roots: roots})
	for _, path := range []string{"instance/ageage.db", "fixtures/alias", "fixtures/link"} {
		_, err := invoke(t.Context(), read, map[string]any{"path": path})
		requireCategory(t, err, policy.PermissionDenied)
		_, err = invoke(t.Context(), NewFileWrite(roots), map[string]any{"path": path, "content": "changed"})
		requireCategory(t, err, policy.PermissionDenied)
		_, _, err = roots.OpenLocalAttachment(filepath.Join(dir, path))
		requireCategory(t, err, policy.PermissionDenied)
		_, err = searchPath(roots, path, false)
		requireCategory(t, err, policy.PermissionDenied)
		options.RW = []string{path}
		_, err = NewRootSet(options)
		requireCategory(t, err, policy.PermissionDenied)
	}
	_, err = searchPath(roots, ".", false)
	requireCategory(t, err, policy.PermissionDenied)
	err = checkSearchLinks(t.Context(), filepath.Join(dir, "fixtures"), roots.protected)
	requireCategory(t, err, policy.PermissionDenied)
	requireText(t, execute(t, t.Context(), read, map[string]any{"path": "fixtures/ageage.db"}).Text, "sample")
	file, _, err := roots.OpenLocalAttachment(filepath.Join(dir, "fixtures", "ageage.db"))
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	execute(t, t.Context(), NewFileWrite(roots), map[string]any{"path": "fixtures/master.key", "content": "fixture"})
}
