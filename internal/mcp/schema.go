package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"
)

const defaultSchemaBytes = 16 << 10

// CleanSchema normalizes object schemas for publication to the tool registry.
func CleanSchema(input any, maxBytes int) (json.RawMessage, error) {
	if maxBytes <= 0 {
		maxBytes = defaultSchemaBytes
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("encode input schema: %w", err)
	}
	if len(encoded) > maxBytes {
		return nil, fmt.Errorf("input schema exceeds %d bytes", maxBytes)
	}
	var root map[string]any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil || root == nil {
		return nil, fmt.Errorf("input schema must be an object")
	}
	if kind, exists := root["type"]; exists && kind != "object" {
		return nil, fmt.Errorf("input schema must describe an object")
	}
	root["type"] = "object"
	if _, exists := root["properties"]; !exists {
		root["properties"] = map[string]any{}
	}
	if err := cleanNode(root); err != nil {
		return nil, err
	}
	encoded, err = json.Marshal(root)
	if err != nil {
		return nil, err
	}
	if len(encoded) > maxBytes {
		return nil, fmt.Errorf("cleaned input schema exceeds %d bytes", maxBytes)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(encoded, &schema); err != nil {
		return nil, fmt.Errorf("invalid input schema: %w", err)
	}
	if _, err := schema.Resolve(nil); err != nil {
		return nil, fmt.Errorf("invalid input schema: %w", err)
	}
	return encoded, nil
}

func cleanNode(value any) error {
	if _, ok := value.(bool); ok {
		return nil
	}
	node, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("expected a JSON schema object or boolean")
	}
	for key, child := range node {
		switch key {
		case "$schema", "$id":
			delete(node, key)
		case "$ref", "$dynamicRef", "$recursiveRef":
			return fmt.Errorf("input schema contains unsupported %s references; supply an inline schema", key)
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
			entries, ok := child.(map[string]any)
			if !ok {
				return fmt.Errorf("schema keyword %s must be an object", key)
			}
			for _, sub := range entries {
				if err := cleanNode(sub); err != nil {
					return err
				}
			}
		case "dependencies":
			entries, ok := child.(map[string]any)
			if !ok {
				return fmt.Errorf("schema keyword %s must be an object", key)
			}
			for _, sub := range entries {
				if _, ok := sub.([]any); !ok {
					if err := cleanNode(sub); err != nil {
						return err
					}
				}
			}
		case "allOf", "anyOf", "oneOf", "prefixItems", "items":
			if entries, ok := child.([]any); ok {
				for _, sub := range entries {
					if err := cleanNode(sub); err != nil {
						return err
					}
				}
			} else if key == "items" {
				if err := cleanNode(child); err != nil {
					return err
				}
			} else {
				return fmt.Errorf("schema keyword %s must be an array", key)
			}
		case "additionalProperties", "additionalItems", "unevaluatedProperties", "unevaluatedItems", "propertyNames", "contains", "not", "if", "then", "else", "contentSchema":
			if err := cleanNode(child); err != nil {
				return err
			}
		}
	}
	return nil
}
