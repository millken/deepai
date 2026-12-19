package workflow

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

func validateJSONObjectSchema(raw []byte) error {
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return fmt.Errorf("parse JSON schema: %w", err)
	}
	if schema.Type != "object" {
		return fmt.Errorf("output schema must have top-level type \"object\", got %q", schema.Type)
	}
	if _, err := schema.Resolve(nil); err != nil {
		return fmt.Errorf("resolve JSON schema: %w", err)
	}
	return nil
}

// extractJSON returns the last balanced JSON object in text.
func extractJSON(text string) string {
	lastEnd := -1
	lastStart := -1
	offset := 0
	for offset < len(text) {
		start := strings.IndexByte(text[offset:], '{')
		if start < 0 {
			break
		}
		start += offset
		depth := 0
		inStr := false
		escape := false
		end := -1
	loop:
		for i := start; i < len(text); i++ {
			ch := text[i]
			if escape {
				escape = false
				continue
			}
			if ch == '\\' && inStr {
				escape = true
				continue
			}
			if ch == '"' {
				inStr = !inStr
				continue
			}
			if inStr {
				continue
			}
			switch ch {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					end = i + 1
					break loop
				}
			}
		}
		if end > start {
			lastStart = start
			lastEnd = end
			offset = end
		} else {
			offset = start + 1
		}
	}
	if lastStart < 0 {
		return ""
	}
	return text[lastStart:lastEnd]
}
