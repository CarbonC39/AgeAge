// Package docs embeds the concise runtime reference documentation exposed to
// the agent under .ageage/docs/.
package docs

import (
	"embed"
	"sort"
	"strings"
)

//go:embed *.md
var files embed.FS

// Prefix is the virtual read-only directory exposed to file_read.
const Prefix = ".ageage/docs/"

// Read returns the contents of an embedded markdown document by filename
// (for example, "runtime.md"). It returns ("", false) if not found.
func Read(name string) (string, bool) {
	if name == "" || strings.ContainsAny(name, `/\`) || !strings.HasSuffix(name, ".md") {
		return "", false
	}
	data, err := files.ReadFile(name)
	if err != nil {
		return "", false
	}
	return string(data), true
}

// Names returns the sorted list of embedded markdown document filenames.
func Names() []string {
	entries, err := files.ReadDir(".")
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}

// Paths returns the sorted virtual .ageage/docs/ paths for all embedded docs.
func Paths() []string {
	names := Names()
	paths := make([]string, len(names))
	for i, name := range names {
		paths[i] = Prefix + name
	}
	return paths
}
