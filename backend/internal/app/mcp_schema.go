package app

import (
	"context"
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"unicode/utf8"
)

type mcpTool struct {
	Name, Description         string
	InputSchema, OutputSchema map[string]any
	Scopes                    []string
	Mutating                  bool
	Run                       func(context.Context, mcpGrant, map[string]any) (map[string]any, error)
	Reauthorize               func(context.Context, mcpGrant, map[string]any) error
}

type mcpToolError struct {
	code, message string
}

func (e *mcpToolError) Error() string { return e.message }

func mcpErr(code, message string) error {
	return &mcpToolError{code: code, message: message}
}

func mcpObject(properties map[string]any, required ...string) map[string]any {
	if properties == nil {
		properties = map[string]any{}
	}
	schema := map[string]any{
		"type": "object", "properties": properties, "additionalProperties": false,
	}
	if len(required) != 0 {
		schema["required"] = required
	}
	return schema
}

// Validate the schema vocabulary used by Finder declarations. Tool handlers
// still validate semantic constraints and authorize the concrete operation.
func mcpInvalidArgument(schema map[string]any, value any, at string) string {
	if expected, passed := schema["const"]; passed && !reflect.DeepEqual(value, expected) {
		return at
	}
	switch kinds := schema["type"].(type) {
	case string:
		if !mcpKindMatches(kinds, value) {
			return at
		}
	case []string:
		if !slices.ContainsFunc(kinds, func(kind string) bool { return mcpKindMatches(kind, value) }) {
			return at
		}
	}
	switch options := schema["enum"].(type) {
	case []string:
		text, ok := value.(string)
		if !ok || !slices.Contains(options, text) {
			return at
		}
	case []any:
		if !slices.ContainsFunc(options, func(option any) bool { return reflect.DeepEqual(option, value) }) {
			return at
		}
	}
	for _, key := range []string{"anyOf", "oneOf", "allOf"} {
		var variants []map[string]any
		switch raw := schema[key].(type) {
		case []map[string]any:
			variants = raw
		case []any:
			for _, entry := range raw {
				if candidate, ok := entry.(map[string]any); ok {
					variants = append(variants, candidate)
				}
			}
		}
		if len(variants) == 0 {
			continue
		}
		matches := 0
		for _, candidate := range variants {
			if mcpInvalidArgument(candidate, value, at) == "" {
				matches++
			}
		}
		if key == "anyOf" && matches == 0 || key == "oneOf" && matches != 1 || key == "allOf" && matches != len(variants) {
			return at
		}
	}
	switch value := value.(type) {
	case map[string]any:
		if required, ok := schema["required"].([]string); ok {
			for _, key := range required {
				if _, found := value[key]; !found {
					return at + "." + key
				}
			}
		}
		properties, _ := schema["properties"].(map[string]any)
		for key, element := range value {
			child, found := properties[key]
			if !found && schema["additionalProperties"] == false {
				return at + "." + key
			}
			if childSchema, ok := child.(map[string]any); ok {
				if invalid := mcpInvalidArgument(childSchema, element, at+"."+key); invalid != "" {
					return invalid
				}
			}
		}
	case []any:
		if !mcpInBounds(schema, int64(len(value)), "minItems", "maxItems") {
			return at
		}
		if item, ok := schema["items"].(map[string]any); ok {
			for i, element := range value {
				if invalid := mcpInvalidArgument(item, element, at+"["+strconv.Itoa(i)+"]"); invalid != "" {
					return invalid
				}
			}
		}
	case string:
		if schema["minLength"] != nil || schema["maxLength"] != nil {
			if !mcpInBounds(schema, int64(utf8.RuneCountInString(value)), "minLength", "maxLength") {
				return at
			}
		}
		if pattern, ok := schema["pattern"].(string); ok {
			if matches, err := regexp.MatchString(pattern, value); err != nil || !matches {
				return at
			}
		}
	case json.Number:
		if integer, err := value.Int64(); err == nil && !mcpInBounds(schema, integer, "minimum", "maximum") {
			return at
		}
	}
	return ""
}

func mcpInBounds(schema map[string]any, count int64, lowKey, highKey string) bool {
	limit := func(key string) (int64, bool) {
		switch value := schema[key].(type) {
		case int:
			return int64(value), true
		case int64:
			return value, true
		case json.Number:
			n, err := value.Int64()
			return n, err == nil
		default:
			return 0, false
		}
	}
	low, hasLow := limit(lowKey)
	high, hasHigh := limit(highKey)
	return (!hasLow || count >= low) && (!hasHigh || count <= high)
}

func mcpKindMatches(kind string, value any) bool {
	switch kind {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "integer":
		number, ok := value.(json.Number)
		if !ok {
			return false
		}
		_, err := number.Int64()
		return err == nil
	case "number":
		_, ok := value.(json.Number)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "null":
		return value == nil
	default:
		return false
	}
}
