package sandbox

import (
	"os"
	"sort"
	"strings"
)

var defaultEnv = []string{
	"PATH", "HOME", "TMPDIR", "LANG", "TERM", "TZ", "SSL_CERT_FILE", "NIX_SSL_CERT_FILE",
	"LC_ALL", "LC_ADDRESS", "LC_COLLATE", "LC_CTYPE", "LC_IDENTIFICATION",
	"LC_MEASUREMENT", "LC_MESSAGES", "LC_MONETARY", "LC_NAME", "LC_NUMERIC",
	"LC_PAPER", "LC_TELEPHONE", "LC_TIME",
}

// SafeEnv inherits named defaults and explicit passthrough variables. The
// credential and execution-control filter also applies to explicit overrides.
func SafeEnv(extra map[string]string, passthrough []string) []string {
	return safeEnv(extra, passthrough, safeName)
}

func SafeEnvWithExplicit(extra map[string]string, passthrough []string) []string {
	return safeEnv(extra, passthrough, validEnvName)
}

func safeEnv(extra map[string]string, passthrough []string, allowExtra func(string) bool) []string {
	values := make(map[string]string)
	for _, names := range [][]string{defaultEnv, passthrough} {
		for _, name := range names {
			if safeName(name) {
				if value, ok := os.LookupEnv(name); ok {
					values[name] = value
				}
			}
		}
	}
	for name, value := range extra {
		if allowExtra(name) && !strings.ContainsRune(value, 0) {
			values[name] = value
		}
	}
	result := make([]string, 0, len(values))
	for name, value := range values {
		result = append(result, name+"="+value)
	}
	sort.Strings(result)
	return result
}

func validEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i, ch := range name {
		if ch != '_' && (ch < 'A' || ch > 'Z') && (ch < 'a' || ch > 'z') && (i == 0 || ch < '0' || ch > '9') {
			return false
		}
	}
	upper := strings.ToUpper(name)
	switch upper {
	case "SSH_AUTH_SOCK", "XDG_RUNTIME_DIR", "BASH_ENV", "ENV", "GCONV_PATH", "LOCPATH", "IFS", "NODE_OPTIONS", "PYTHONPATH", "PYTHONSTARTUP", "GIT_SSH_COMMAND":
		return false
	}
	return !strings.HasPrefix(upper, "LD_") && !strings.HasPrefix(upper, "DYLD_")
}

func safeName(name string) bool {
	if !validEnvName(name) {
		return false
	}
	upper := strings.ToUpper(name)
	for _, prefix := range []string{"AGEAGE_", "MATRIX_", "OPENAI_"} {
		if strings.HasPrefix(upper, prefix) {
			return false
		}
	}
	for _, suffix := range []string{"_KEY", "_TOKEN", "_SECRET", "_PASSWORD", "_COOKIE", "_AUTHORIZATION"} {
		if upper == strings.TrimPrefix(suffix, "_") || strings.HasSuffix(upper, suffix) {
			return false
		}
	}
	return true
}
