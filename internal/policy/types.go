package policy

import (
	"context"
	"encoding/json"
	"time"
)

type Action string

const (
	Allow Action = "allow"
	Ask   Action = "ask"
	Deny  Action = "deny"
)

type Risk string

const (
	Low    Risk = "low"
	Medium Risk = "medium"
	High   Risk = "high"
)

type OpClass string

const (
	ReadOnly      OpClass = "read_only"
	Network       OpClass = "network"
	SensitiveData OpClass = "sensitive_data"
	Mutation      OpClass = "mutation"
)

type Rule struct {
	Tool, Risk, Path, Command string
	ReadOnly                  *bool
	Action                    Action
}

type ToolMeta struct {
	Name                                         string
	ReadOnly, Idempotent, Network, SensitiveData bool
	Risk                                         Risk
	Timeout                                      time.Duration
	UntrustedMCP                                 bool
}

type ErrorEnvelope struct {
	Category  string `json:"category"`
	Retryable bool   `json:"retryable"`
	Message   string `json:"message"`
	Hint      string `json:"hint,omitempty"`
}

func (e ErrorEnvelope) Error() string { return e.Message }

func (e ErrorEnvelope) MarshalJSON() ([]byte, error) {
	type details ErrorEnvelope
	return json.Marshal(struct {
		Error details `json:"error"`
	}{Error: details(e)})
}

const (
	InvalidArgs      = "invalid_args"
	PermissionDenied = "permission_denied"
	ApprovalDenied   = "approval_denied"
	ApprovalTimeout  = "approval_timeout"
	SandboxError     = "sandbox_error"
	NotFound         = "not_found"
	Conflict         = "conflict"
	RateLimited      = "rate_limited"
	NetworkBlocked   = "network_blocked"
	Timeout          = "timeout"
	Internal         = "internal"
)

func failure(category, message string) *ErrorEnvelope {
	return &ErrorEnvelope{Category: category, Message: message}
}

type Tool interface {
	Name() string
	Description() string
	Parameters() any
	Meta() ToolMeta
	Execute(context.Context, json.RawMessage) (ToolResult, error)
}

type ToolResult struct {
	Text      string
	Parts     []ImagePart
	Resources []string
}

type ImagePart struct {
	URL      string
	MIMEType string
	Data     []byte
}

// ActionClassifier is implemented by trusted adapters for composite tools.
// The classifier receives normalized arguments before credential injection.
type ActionClassifier interface {
	ClassifyAction(args json.RawMessage) (ActionInfo, error)
}

type ActionInfo struct {
	Meta           ToolMeta
	ActionKey      string
	ActionLabel    string
	CanonicalScope string
	Summary        string
	CrossDomain    bool
}

type ScrubFunc func(string) string
