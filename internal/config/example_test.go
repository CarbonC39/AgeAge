package config

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestFullConfigExample(t *testing.T) {
	paths := testPaths(t)
	raw, err := os.ReadFile("../../config.example.toml")
	must(t, err)
	if string(raw) != FullConfigTemplate() {
		t.Fatal("root example differs from embedded example")
	}
	writeConfig(t, paths, string(raw))
	_, err = Load(paths)
	must(t, err)

	// Exercise keys in the optional examples through the same strict loader.
	commented := regexp.MustCompile(`(?m)^# (\[\[?[a-z_]|[a-z_.]+ = )`)
	expanded := commented.ReplaceAllString(string(raw), "$1")
	writeConfig(t, paths, expanded)
	cfg, err := Load(paths)
	must(t, err)
	if len(cfg.LLM.Tiers) != 1 || len(cfg.Multimodal.Converters) != 1 || len(cfg.MCP.Servers) != 1 || len(cfg.Permissions) != 2 {
		t.Fatal("missing optional examples")
	}
}

func TestBashApprovalConfig(t *testing.T) {
	for _, tc := range []struct {
		name, source, approval, wantErr string
	}{
		{name: "default", approval: "dangerous"},
		{name: "always", source: "[tools.bash]\napproval = 'always'", approval: "always"},
		{name: "never", source: "[tools.bash]\napproval = 'never'\nextra_dangerous = ['git *']", approval: "never"},
		{name: "unknown key", source: "[tools.bash]\nother = true", wantErr: "unknown configuration keys"},
		{name: "invalid mode", source: "[tools.bash]\napproval = 'sometimes'", wantErr: "must be one of"},
		{name: "empty pattern", source: "[tools.bash]\nextra_dangerous = [' ']", wantErr: "must be nonempty"},
		{name: "unsandboxed default", source: "[sandbox]\nbackend = 'none'\nnetwork = 'allow'\n", wantErr: "approval must be always"},
		{name: "unsandboxed dangerous", source: "[sandbox]\nbackend = 'none'\nnetwork = 'allow'\n[tools.bash]\napproval = 'dangerous'", wantErr: "approval must be always"},
		{name: "unsandboxed never", source: "[sandbox]\nbackend = 'none'\nnetwork = 'allow'\n[tools.bash]\napproval = 'never'", wantErr: "approval must be always"},
		{name: "unsandboxed always", source: "[sandbox]\nbackend = 'none'\nnetwork = 'allow'\n[tools.bash]\napproval = 'always'", approval: "always"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := testPaths(t)
			writeConfig(t, paths, tc.source)
			cfg, err := Load(paths)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Load error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			must(t, err)
			if cfg.Tools.Bash.Approval != tc.approval {
				t.Fatalf("approval = %q, want %q", cfg.Tools.Bash.Approval, tc.approval)
			}
		})
	}
}
