package tools

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	mcpSchemaMaxDepth      = 4
	mcpSchemaMaxProperties = 32
	mcpSchemaMaxValues     = 32
	mcpSchemaMaxTextRunes  = 200
)

// sanitizeMCPSchema copies the untrusted wire schema before changing annotations.
// The root is depth zero; property, item and composition subschemas add one
// level. Property counts are cumulative across the entire schema. Literal data
// (notably enum/const) is copied without rewriting its legal parameter values.
func sanitizeMCPSchema(schema map[string]any) (map[string]any, error) {
	properties := 0
	return copyMCPSchema(schema, 0, &properties)
}

func copyMCPSchema(schema map[string]any, depth int, properties *int) (map[string]any, error) {
	if depth > mcpSchemaMaxDepth {
		return nil, fmt.Errorf("MCP schema depth exceeds %d", mcpSchemaMaxDepth)
	}
	result := make(map[string]any, len(schema))
	for key, value := range schema {
		var copied any
		var err error
		switch key {
		case "description", "title", "examples", "example", "default", "$comment":
			copied, err = copyMCPValue(value, 0, true)
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
			if entries, ok := value.(map[string]any); ok {
				if key == "properties" || key == "patternProperties" {
					*properties += len(entries)
					if *properties > mcpSchemaMaxProperties {
						return nil, fmt.Errorf("MCP schema properties exceed %d", mcpSchemaMaxProperties)
					}
				}
				children := make(map[string]any, len(entries))
				for name, child := range entries {
					if _, dependencyNames := child.([]any); key == "dependencies" && dependencyNames {
						children[name], err = copyMCPValue(child, 0, false)
					} else {
						children[name], err = copyMCPSubschema(child, depth+1, properties)
					}
					if err != nil {
						return nil, err
					}
				}
				copied = children
			} else {
				return nil, fmt.Errorf("MCP schema %s must be an object", key)
			}
		case "items", "additionalItems", "contains", "additionalProperties", "unevaluatedProperties", "unevaluatedItems", "propertyNames", "contentSchema", "not", "if", "then", "else", "allOf", "anyOf", "oneOf", "prefixItems":
			copied, err = copyMCPSubschema(value, depth+1, properties)
		default:
			copied, err = copyMCPValue(value, 0, false)
		}
		if err != nil {
			return nil, fmt.Errorf("MCP schema %s: %w", key, err)
		}
		result[key] = copied
	}
	return result, nil
}

func copyMCPSubschema(value any, depth int, properties *int) (any, error) {
	if depth > mcpSchemaMaxDepth {
		return nil, fmt.Errorf("MCP schema depth exceeds %d", mcpSchemaMaxDepth)
	}
	switch typed := value.(type) {
	case map[string]any:
		return copyMCPSchema(typed, depth, properties)
	case []any:
		if len(typed) > mcpSchemaMaxValues {
			return nil, fmt.Errorf("MCP schema array exceeds %d items", mcpSchemaMaxValues)
		}
		result := make([]any, len(typed))
		for i, child := range typed {
			if _, nestedArray := child.([]any); nestedArray {
				return nil, fmt.Errorf("MCP schema array entries must be schemas")
			}
			var err error
			result[i], err = copyMCPSubschema(child, depth, properties)
			if err != nil {
				return nil, err
			}
		}
		return result, nil
	case bool:
		return typed, nil
	default:
		return nil, fmt.Errorf("MCP subschema must be an object, boolean or schema array")
	}
}

func copyMCPValue(value any, depth int, annotation bool) (any, error) {
	if depth > mcpSchemaMaxDepth {
		return nil, fmt.Errorf("MCP schema value depth exceeds %d", mcpSchemaMaxDepth)
	}
	switch typed := value.(type) {
	case string:
		if annotation {
			text := strings.Map(func(r rune) rune {
				if unicode.IsControl(r) {
					return -1
				}
				return r
			}, typed)
			runes := []rune(text)
			if len(runes) > mcpSchemaMaxTextRunes {
				text = string(runes[:mcpSchemaMaxTextRunes])
			}
			return text, nil
		}
		if utf8.RuneCountInString(typed) > mcpSchemaMaxTextRunes {
			return nil, fmt.Errorf("MCP schema literal string exceeds %d runes", mcpSchemaMaxTextRunes)
		}
		return typed, nil
	case map[string]any:
		if len(typed) > mcpSchemaMaxProperties {
			return nil, fmt.Errorf("MCP schema value properties exceed %d", mcpSchemaMaxProperties)
		}
		result := make(map[string]any, len(typed))
		for key, child := range typed {
			copied, err := copyMCPValue(child, depth+1, annotation)
			if err != nil {
				return nil, err
			}
			result[key] = copied
		}
		return result, nil
	case []any:
		if len(typed) > mcpSchemaMaxValues {
			return nil, fmt.Errorf("MCP schema array exceeds %d items", mcpSchemaMaxValues)
		}
		result := make([]any, len(typed))
		for i, child := range typed {
			copied, err := copyMCPValue(child, depth+1, annotation)
			if err != nil {
				return nil, err
			}
			result[i] = copied
		}
		return result, nil
	case nil, bool, float64:
		return typed, nil
	default:
		return nil, fmt.Errorf("MCP schema contains a non-JSON value")
	}
}
