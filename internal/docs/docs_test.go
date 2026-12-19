package docs

import (
	"slices"
	"strings"
	"testing"
)

func TestEmbeddedDocsExistAndNonEmpty(t *testing.T) {
	expected := []string{"runtime.md", "troubleshooting.md", "workflow.md"}
	got := Names()
	if !slices.Equal(got, expected) {
		t.Fatalf("Names() = %v, want %v", got, expected)
	}

	for _, name := range expected {
		content, ok := Read(name)
		if !ok {
			t.Fatalf("Read(%q) returned ok=false", name)
		}
		trimmed := strings.TrimSpace(content)
		if trimmed == "" {
			t.Fatalf("Read(%q) returned empty content", name)
		}
		lines := strings.Count(trimmed, "\n") + 1
		if lines > 80 {
			t.Fatalf("doc %q has %d lines, want <= 80", name, lines)
		}
	}
}

func TestReadRejectsInvalidNames(t *testing.T) {
	cases := []string{"", "missing.md", "../runtime.md", "sub/runtime.md", "docs.go"}
	for _, name := range cases {
		if _, ok := Read(name); ok {
			t.Fatalf("Read(%q) returned ok=true, want false", name)
		}
	}
}
