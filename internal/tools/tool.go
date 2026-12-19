package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"ageage/internal/policy"
	"ageage/internal/store"
)

// Scope carries trusted runtime information. Callers attach it before dispatch.
type Scope = policy.CallerScope

func WithScope(ctx context.Context, scope Scope) context.Context {
	return policy.WithCallerScope(ctx, scope)
}

func ScopeFromContext(ctx context.Context) Scope {
	scope, _ := policy.CallerScopeFromContext(ctx)
	return scope
}

type schema map[string]any

func described(description string, spec schema) schema {
	spec["description"] = description
	return spec
}

func object(properties schema, required ...string) schema {
	s := schema{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) != 0 {
		s["required"] = required
	}
	return s
}

func choice(values ...string) schema {
	return schema{"type": "string", "enum": values}
}

func integer(minimum, maximum int64) schema {
	return schema{"type": "integer", "minimum": minimum, "maximum": maximum}
}

func array(items schema, maximum int) schema {
	return schema{"type": "array", "items": items, "maxItems": maximum}
}

func str() schema      { return schema{"type": "string"} }
func nonempty() schema { return schema{"type": "string", "minLength": 1} }
func boolean() schema  { return schema{"type": "boolean"} }

func validate(s schema, value any, field string) error {
	invalid := func() error {
		return fail(policy.InvalidArgs, fmt.Sprintf("Invalid value for %s.", field))
	}
	switch s["type"] {
	case "object":
		fields, ok := value.(map[string]any)
		if !ok {
			return invalid()
		}
		properties := s["properties"].(schema)
		required, _ := s["required"].([]string)
		for _, name := range required {
			if _, exists := fields[name]; !exists {
				return fail(policy.InvalidArgs, fmt.Sprintf("Missing required field %q.", name))
			}
		}
		for name, item := range fields {
			spec, exists := properties[name]
			if !exists {
				return fail(policy.InvalidArgs, fmt.Sprintf("Unknown field %q.", name))
			}
			if err := validate(spec.(schema), item, name); err != nil {
				return err
			}
		}
	case "string":
		v, ok := value.(string)
		if !ok {
			return invalid()
		}
		minimum, _ := s["minLength"].(int)
		maximum, _ := s["maxLength"].(int)
		if utf8.RuneCountInString(v) < minimum || (maximum > 0 && utf8.RuneCountInString(v) > maximum) {
			return invalid()
		}
		if values, ok := s["enum"].([]string); ok {
			for _, candidate := range values {
				if candidate == v {
					return nil
				}
			}
			return invalid()
		}
	case "integer":
		n, ok := value.(json.Number)
		if !ok {
			return invalid()
		}
		v, err := n.Int64()
		if err != nil || v < s["minimum"].(int64) || v > s["maximum"].(int64) {
			return invalid()
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return invalid()
		}
	case "array":
		items, ok := value.([]any)
		if !ok || len(items) > s["maxItems"].(int) {
			return invalid()
		}
		for _, item := range items {
			if err := validate(s["items"].(schema), item, field); err != nil {
				return err
			}
		}
	}
	return nil
}

type tool[A any] struct {
	meta        policy.ToolMeta
	description string
	parameters  schema
	run         func(context.Context, A) (policy.ToolResult, error)
}

func (t tool[A]) Name() string          { return t.meta.Name }
func (t tool[A]) Meta() policy.ToolMeta { return t.meta }
func (t tool[A]) Description() string   { return t.description }
func (t tool[A]) Parameters() any       { return t.parameters }

func (t tool[A]) decode(raw json.RawMessage) (A, error) {
	var args A
	if !json.Valid(raw) {
		return args, fail(policy.InvalidArgs, "Tool arguments must be valid JSON.")
	}
	var value any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return args, fail(policy.InvalidArgs, "Tool arguments could not be decoded.")
	}
	if err := validate(t.parameters, value, "tool arguments"); err != nil {
		return args, err
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return args, fail(policy.InvalidArgs, "Tool arguments could not be decoded.")
	}
	return args, nil
}

func (t tool[A]) Execute(ctx context.Context, raw json.RawMessage) (policy.ToolResult, error) {
	args, err := t.decode(raw)
	if err != nil {
		return policy.ToolResult{}, err
	}
	result, err := t.run(ctx, args)
	return result, structured(err)
}

type classifiedTool[A any] struct {
	tool[A]
	classify func(A) (policy.ActionInfo, error)
}

func (t classifiedTool[A]) ClassifyAction(raw json.RawMessage) (policy.ActionInfo, error) {
	args, err := t.decode(raw)
	if err != nil {
		return policy.ActionInfo{}, err
	}
	action, err := t.classify(args)
	return action, structured(err)
}

var _ policy.Tool = tool[struct{}]{}
var _ policy.ActionClassifier = classifiedTool[struct{}]{}

func readMeta(name string) policy.ToolMeta {
	return policy.ToolMeta{Name: name, ReadOnly: true, Idempotent: true, Risk: policy.Low}
}

func action(meta policy.ToolMeta, key, path, summary string) policy.ActionInfo {
	return policy.ActionInfo{Meta: meta, ActionKey: key, CanonicalScope: path, Summary: summary}
}

func fail(category, message string) *policy.ErrorEnvelope {
	return &policy.ErrorEnvelope{Category: category, Message: message}
}

func retry(category, message string) *policy.ErrorEnvelope {
	return &policy.ErrorEnvelope{Category: category, Message: message, Retryable: true}
}

func structured(err error) error {
	if err == nil {
		return nil
	}
	var envelope *policy.ErrorEnvelope
	if errors.As(err, &envelope) {
		return envelope
	}
	var value policy.ErrorEnvelope
	if errors.As(err, &value) {
		return &value
	}
	if errors.Is(err, context.Canceled) {
		return fail(policy.Timeout, err.Error())
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return retry(policy.Timeout, err.Error())
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, store.ErrNotFound) {
		return fail(policy.NotFound, err.Error())
	}
	if errors.Is(err, os.ErrPermission) {
		return fail(policy.PermissionDenied, err.Error())
	}
	if errors.Is(err, store.ErrStagedQuota) || errors.Is(err, store.ErrStagedTooLarge) || strings.Contains(strings.ToLower(err.Error()), "upload limit") {
		return fail("limit_exceeded", err.Error())
	}
	return fail(policy.Internal, err.Error())
}

func seconds(value int, fallback time.Duration) time.Duration {
	if value == 0 {
		return fallback
	}
	return time.Duration(value) * time.Second
}
