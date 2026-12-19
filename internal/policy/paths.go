package policy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// PathField declares a top-level local filesystem argument for a tool.
type PathField struct {
	Name            string
	Default         string
	ReadOnly        bool
	AllowAttachment bool
}

// BuiltinPathFields returns the local filesystem arguments of built-in tools.
func BuiltinPathFields() map[string][]PathField {
	fields := make(map[string][]PathField, len(builtinPathFields))
	for name, paths := range builtinPathFields {
		fields[name] = slices.Clone(paths)
	}
	return fields
}

var builtinPathFields = map[string][]PathField{
	"file_read":   {{Name: "path", ReadOnly: true, AllowAttachment: true}},
	"file_write":  {{Name: "path"}},
	"file_edit":   {{Name: "path"}},
	"file_delete": {{Name: "path"}},
	"send_file":   {{Name: "path", ReadOnly: true, AllowAttachment: true}},
	"grep":        {{Name: "path", ReadOnly: true, Default: "."}},
	"glob":        {{Name: "path", ReadOnly: true, Default: "."}},
	"bash":        {{Name: "cwd", ReadOnly: true, Default: "."}},
}

type checkedPath struct {
	field PathField
	path  string
}

var attachmentRef = regexp.MustCompile(`^attachment:att-[A-Za-z0-9_-]+$`)

func (cfg Config) localPaths(tool string, args map[string]any) ([]checkedPath, error) {
	if strings.HasPrefix(tool, "mcp__") || strings.HasPrefix(tool, "web_") || strings.HasPrefix(tool, "browser_") {
		return nil, nil
	}
	fields, configured := cfg.PathFields[tool]
	if !configured {
		fields = builtinPathFields[tool]
	}
	var paths []checkedPath
	for _, field := range fields {
		value, exists := args[field.Name]
		if !exists {
			if field.Default == "" {
				continue
			}
			value = field.Default
		}
		name, ok := value.(string)
		if !ok || name == "" || strings.ContainsRune(name, 0) {
			return nil, failure(InvalidArgs, "A filesystem argument must be a nonempty path.")
		}
		if tool == "file_read" && field.Name == "path" && cfg.VirtualRead != nil && cfg.VirtualRead(cfg.WorkDir, name) {
			continue
		}
		if field.AllowAttachment && attachmentRef.MatchString(name) {
			continue
		}
		if strings.Contains(name, "{{cred:") {
			return nil, failure(PermissionDenied, "Credential references are blocked in filesystem arguments.")
		}
		path := expandHome(name, cfg.HomeDir)
		if !filepath.IsAbs(path) {
			path = filepath.Join(cfg.WorkDir, path)
		}
		path = filepath.Clean(path)
		resolved, err := resolvePath(path)
		if err != nil || cfg.protected(path) || cfg.protected(resolved) ||
			(!withinRoots(resolved, cfg.RO) && !withinRoots(resolved, cfg.RW)) {
			return nil, failure(PermissionDenied, "Filesystem access is outside the instance's allowed mounts.")
		}
		paths = append(paths, checkedPath{field: field, path: resolved})
	}
	return paths, nil
}

// IsGitPath identifies the one reserved path component across workspaces.
// Instance files are protected by their configured paths, regardless of name.
func IsGitPath(path string) bool {
	for part := range strings.SplitSeq(path, string(filepath.Separator)) {
		if strings.EqualFold(part, ".git") {
			return true
		}
	}
	return false
}

// WithinProtectedPath also covers case aliases on case-insensitive filesystems.
// Use exact path comparisons for granting access.
func WithinProtectedPath(root, path string) bool {
	return within(strings.ToLower(root), strings.ToLower(path))
}

func (cfg Config) protected(path string) bool {
	if IsGitPath(path) {
		return true
	}
	if cfg.ConfigDir != "" && (WithinProtectedPath(cfg.ConfigDir, path) || WithinProtectedPath(path, cfg.ConfigDir)) {
		editable := filepath.Join(cfg.ConfigDir, "config.toml")
		if path != editable || (!contains(cfg.RO, editable) && !contains(cfg.RW, editable)) {
			return true
		}
	}
	for _, root := range cfg.ProtectedPaths {
		if WithinProtectedPath(root, path) || WithinProtectedPath(path, root) {
			return true
		}
	}
	return false
}

func contains(names []string, name string) bool {
	for _, candidate := range names {
		if name == candidate {
			return true
		}
	}
	return false
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (cfg Config) writable(path string) bool {
	writableRoot := ""
	for _, root := range cfg.RW {
		if within(root, path) && len(root) > len(writableRoot) {
			writableRoot = root
		}
	}
	if writableRoot == "" {
		return false
	}
	for _, root := range cfg.RO {
		if len(root) >= len(writableRoot) && within(root, path) {
			return false
		}
	}
	return true
}

func withinRoots(path string, roots []string) bool {
	for _, root := range roots {
		if within(root, path) {
			return true
		}
	}
	return false
}

func expandHome(path, home string) string {
	if home != "" {
		if path == "~" {
			return home
		}
		if rest, ok := strings.CutPrefix(path, "~/"); ok {
			return filepath.ToSlash(home) + "/" + rest
		}
	}
	return path
}

// resolvePath resolves existing ancestors as well as a path that can be
// created. A dangling symlink is an error.
func resolvePath(path string) (string, error) {
	suffix := []string{}
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return "", errors.New("could not resolve filesystem path")
		}
		parent := filepath.Dir(path)
		if path == parent {
			return "", err
		}
		suffix = append(suffix, filepath.Base(path))
		path = parent
	}
}

func decodeObject(raw json.RawMessage) (map[string]any, error) {
	if !json.Valid(raw) {
		return nil, failure(InvalidArgs, "Tool arguments must be a JSON object.")
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, failure(InvalidArgs, "Tool arguments must be a JSON object.")
	}
	// A single interpretation is required when arguments are hashed and approved.
	value, err := decodeContainer(decoder, '{')
	if err != nil {
		return nil, err
	}
	return value.(map[string]any), nil
}

func decodeContainer(decoder *json.Decoder, start json.Delim) (any, error) {
	readValue := func() (any, error) {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		if delimiter, ok := token.(json.Delim); ok {
			return decodeContainer(decoder, delimiter)
		}
		return token, nil
	}
	var value any
	if start == '{' {
		object := make(map[string]any)
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			name := key.(string)
			if _, exists := object[name]; exists {
				return nil, failure(InvalidArgs, "Tool arguments contain a duplicate field.")
			}
			field, err := readValue()
			if err != nil {
				return nil, err
			}
			object[name] = field
		}
		value = object
	} else {
		array := []any{}
		for decoder.More() {
			item, err := readValue()
			if err != nil {
				return nil, err
			}
			array = append(array, item)
		}
		value = array
	}
	_, err := decoder.Token()
	return value, err
}
