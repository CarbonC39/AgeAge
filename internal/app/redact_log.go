package app

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

const redacted = "[REDACTED]"

var authValue = regexp.MustCompile(`(?im)(["']?(?:proxy-)?authorization["']?[ 	]*[:=][ 	]*(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\r\n,;]+)|\bbearer[ 	]+[A-Za-z0-9._~+/=-]{8,})`)

type secretSet struct {
	mu       sync.Mutex
	values   map[string]bool
	replacer atomic.Pointer[strings.Replacer]
}

// Retain old values because in-flight requests may still hold previous credentials.
func (s *secretSet) add(values ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		s.values = make(map[string]bool)
	}
	changed := false
	for _, value := range values {
		if len(value) >= 8 && !s.values[value] {
			s.values[value], changed = true, true
		}
	}
	if !changed {
		return
	}
	keys := make([]string, 0, len(s.values))
	for value := range s.values {
		keys = append(keys, value)
	}
	slices.SortFunc(keys, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(keys))
	for _, value := range keys {
		pairs = append(pairs, value, redacted)
	}
	s.replacer.Store(strings.NewReplacer(pairs...))
}

func (s *secretSet) scrub(text string) string {
	if replacer := s.replacer.Load(); replacer != nil {
		text = replacer.Replace(text)
	}
	return authValue.ReplaceAllString(text, redacted)
}

type logBinding struct {
	group string
	attrs []slog.Attr
}

type redactHandler struct {
	next     slog.Handler
	secrets  *secretSet
	bindings []logBinding
}

func (h redactHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h redactHandler) Handle(ctx context.Context, record slog.Record) error {
	next := h.next
	for _, binding := range h.bindings {
		if binding.group != "" {
			next = next.WithGroup(h.secrets.scrub(binding.group))
		} else {
			next = next.WithAttrs(h.cleanAttrs(binding.attrs))
		}
	}
	clean := slog.NewRecord(record.Time, record.Level, h.secrets.scrub(record.Message), record.PC)
	record.Attrs(func(attr slog.Attr) bool {
		clean.AddAttrs(h.cleanAttr(attr))
		return true
	})
	return next.Handle(ctx, clean)
}

func (h redactHandler) cleanAttrs(attrs []slog.Attr) []slog.Attr {
	clean := make([]slog.Attr, len(attrs))
	for i, attr := range attrs {
		clean[i] = h.cleanAttr(attr)
	}
	return clean
}

func (h redactHandler) cleanAttr(attr slog.Attr) slog.Attr {
	switch strings.ToLower(attr.Key) {
	case "authorization", "proxy-authorization", "api_key", "x-api-key", "access_token", "token", "secret", "password":
		return slog.String(attr.Key, redacted)
	}
	attr.Key = h.secrets.scrub(attr.Key)
	value := attr.Value.Resolve()
	switch value.Kind() {
	case slog.KindGroup:
		attr.Value = slog.GroupValue(h.cleanAttrs(value.Group())...)
	case slog.KindString:
		attr.Value = slog.StringValue(h.secrets.scrub(value.String()))
	case slog.KindAny:
		if value.Any() != nil {
			attr.Value = slog.StringValue(h.secrets.scrub(fmt.Sprint(value.Any())))
		}
	default:
		attr.Value = value
	}
	return attr
}

func (h redactHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.bindings = append(slices.Clone(h.bindings), logBinding{attrs: slices.Clone(attrs)})
	return h
}

func (h redactHandler) WithGroup(name string) slog.Handler {
	if name != "" {
		h.bindings = append(slices.Clone(h.bindings), logBinding{group: name})
	}
	return h
}
