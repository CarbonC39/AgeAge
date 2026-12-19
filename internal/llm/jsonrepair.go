package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// JSONError identifies a failed JSON operation without including the input.
type JSONError struct {
	Stage string
	Err   error
}

func (e *JSONError) Error() string { return "JSON " + e.Stage + " failed: " + e.Err.Error() }
func (e *JSONError) Unwrap() error { return e.Err }

func RepairAndUnmarshal(raw string, dst any) error {
	value, err := ParseArgs(raw)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	if err := decoder.Decode(dst); err != nil {
		return &JSONError{Stage: "decode", Err: err}
	}
	return nil
}

// ParseArgs preserves valid input byte for byte and repairs only structural syntax.
func ParseArgs(raw string) (json.RawMessage, error) {
	value := json.RawMessage(raw)
	valid := json.Valid(value)
	if !valid {
		value = json.RawMessage(repairJSON(stripFence(raw)))
		valid = json.Valid(value)
	}
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	var decoded json.RawMessage
	if err := decoder.Decode(&decoded); err != nil {
		return nil, &JSONError{Stage: "validation", Err: err}
	}
	if !valid {
		return nil, &JSONError{Stage: "validation", Err: fmt.Errorf("expected one complete JSON value")}
	}
	return value, nil
}

func stripFence(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "```") || len(raw) < 6 || !strings.HasSuffix(raw, "```") {
		return raw
	}
	body := raw[3 : len(raw)-3]
	if len(body) >= 4 && strings.EqualFold(body[:4], "json") {
		body = body[4:]
	}
	return strings.TrimSpace(body)
}

func repairJSON(raw string) string {
	var out, closers []byte
	var quoted, escaped bool
	var previous byte
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		out = append(out, ch)
		if quoted {
			switch {
			case escaped:
				escaped = false
			case ch == '\\':
				escaped = true
			case ch == '"':
				quoted = false
				previous = ch
			}
			continue
		}
		switch ch {
		case ' ', '\t', '\r', '\n':
			continue
		case '"':
			quoted = true
		case '{':
			closers = append(closers, '}')
		case '[':
			closers = append(closers, ']')
		case '}', ']':
			if len(closers) == 0 || closers[len(closers)-1] != ch {
				return raw
			}
			closers = closers[:len(closers)-1]
		case ',':
			next := i + 1
			for next < len(raw) && strings.IndexByte(" \t\r\n", raw[next]) >= 0 {
				next++
			}
			if len(closers) > 0 && previous != '[' && previous != '{' && previous != ',' &&
				previous != ':' && (next == len(raw) || raw[next] == closers[len(closers)-1]) {
				out = out[:len(out)-1]
			}
		}
		previous = ch
	}
	if quoted {
		return raw
	}
	for i := len(closers) - 1; i >= 0; i-- {
		out = append(out, closers[i])
	}
	return string(out)
}
