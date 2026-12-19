package policy

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// CredentialRule permits one credential reference in a specific top-level
// argument for a fully qualified action and canonical target.
type CredentialRule struct {
	Tool, ActionKey, CanonicalScope, Field, Name string
}

const CredentialPattern = `^\{\{cred:([A-Za-z0-9_.-]+)\}\}$`

var credentialRef = regexp.MustCompile(CredentialPattern)

func IsCredentialReference(value string) bool { return credentialRef.MatchString(value) }

func containsCredentialReference(value any) bool {
	switch value := value.(type) {
	case string:
		return credentialRef.MatchString(value)
	case map[string]any:
		for key, item := range value {
			if containsCredentialReference(key) || containsCredentialReference(item) {
				return true
			}
		}
	case []any:
		for _, item := range value {
			if containsCredentialReference(item) {
				return true
			}
		}
	}
	return false
}

func (cfg Config) credentialReferences(info ActionInfo, args map[string]any) (map[string]string, error) {
	blocked := failure(PermissionDenied, "Credential injection is blocked for this tool, field, or scope.")
	if info.Meta.Name == "bash" || info.Meta.UntrustedMCP || cfg.LookupCredential == nil || info.CanonicalScope == "" {
		return nil, blocked
	}
	references := make(map[string]string)
	for key, item := range args {
		if containsCredentialReference(key) {
			return nil, blocked
		}
		if !containsCredentialReference(item) {
			continue
		}
		text, ok := item.(string)
		if !ok {
			return nil, blocked
		}
		match := credentialRef.FindStringSubmatch(text)
		if len(match) == 0 {
			return nil, blocked
		}
		rule := CredentialRule{
			Tool: info.Meta.Name, ActionKey: info.ActionKey, CanonicalScope: info.CanonicalScope,
			Field: key, Name: match[1],
		}
		if !slices.Contains(cfg.Credentials, rule) && (cfg.AuthorizeCredential == nil || !cfg.AuthorizeCredential(rule)) {
			return nil, blocked
		}
		references[key] = match[1]
	}

	return references, nil
}

func (cfg Config) injectCredentials(ctx context.Context, args map[string]any, references map[string]string) (json.RawMessage, []string, error) {
	injected := maps.Clone(args)
	resolved := make(map[string]string)
	var secrets []string
	for field, name := range references {
		secret, ok := resolved[name]
		if !ok {
			var err error
			secret, err = cfg.LookupCredential(ctx, name)
			if err != nil || secret == "" {
				return nil, secrets, failure(PermissionDenied, "An authorized credential could not be loaded.")
			}
			resolved[name] = secret
			secrets = append(secrets, secret)
		}
		injected[field] = secret
	}
	payload, err := json.Marshal(injected)
	if err != nil {
		return nil, secrets, failure(Internal, "Could not encode tool arguments.")
	}
	return payload, secrets, nil
}

func scrubResult(result ToolResult, err error, scrub ScrubFunc, secrets []string) (ToolResult, error) {
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, len(secrets)*2)
	for _, secret := range secrets {
		pairs = append(pairs, secret, "[REDACTED]")
	}
	replacer := strings.NewReplacer(pairs...)
	clean := func(value string) string {
		value = replacer.Replace(value)
		if scrub != nil {
			value = scrub(value)
		}
		return value
	}
	result.Text = clean(result.Text)
	result.Resources = slices.Clone(result.Resources)
	for i := range result.Resources {
		result.Resources[i] = clean(result.Resources[i])
	}
	result.Parts = slices.Clone(result.Parts)
	for i := range result.Parts {
		part := &result.Parts[i]
		part.URL = clean(part.URL)
		part.MIMEType = clean(part.MIMEType)
	}
	if err == nil {
		return result, nil
	}

	var envelope ErrorEnvelope
	var pointer *ErrorEnvelope
	switch {
	case errors.As(err, &pointer) && pointer != nil:
		envelope = *pointer
	case errors.As(err, &envelope):
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		envelope = *contextFailure(err)
	default:
		envelope = ErrorEnvelope{Category: Internal, Message: err.Error()}
	}
	switch envelope.Category {
	case InvalidArgs, PermissionDenied, ApprovalDenied, ApprovalTimeout, SandboxError,
		NotFound, Conflict, RateLimited, NetworkBlocked, Timeout, Internal, "limit_exceeded", "upstream_error":
	default:
		envelope.Category = Internal
	}
	envelope.Message = clean(envelope.Message)
	envelope.Hint = clean(envelope.Hint)
	return result, &envelope
}
