package workflow

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ArgSpec declares a single typed workflow parameter in the /* deepai-workflow */ header.
type ArgSpec struct {
	Type        string `yaml:"type" json:"type"`
	Default     any    `yaml:"default" json:"default,omitempty"`
	Description string `yaml:"description" json:"description,omitempty"`
	Required    bool   `yaml:"required" json:"required,omitempty"`
	Enum        []any  `yaml:"enum" json:"enum,omitempty"`
}

// Header is the parsed metadata from the /* deepai-workflow ... */ comment block.
type Header struct {
	Name        string             `yaml:"name" json:"name,omitempty"`
	Description string             `yaml:"description" json:"description,omitempty"`
	Args        map[string]ArgSpec `yaml:"args" json:"args,omitempty"`
}

const headerOpenMarker = "/* deepai-workflow"

// ParseHeader extracts and parses the /* deepai-workflow ... */ YAML block from
// the top of a workflow script. A script without a header block returns an empty
// Header and nil error.
func ParseHeader(source string) (Header, error) {
	src := strings.TrimPrefix(source, "\uFEFF")
	block, found, err := extractHeaderBlock(src)
	if err != nil {
		return Header{}, err
	}
	if !found {
		return Header{}, nil
	}
	var h Header
	if err := yaml.Unmarshal([]byte(block), &h); err != nil {
		return Header{}, fmt.Errorf("parse deepai-workflow header YAML: %w", err)
	}
	for name, spec := range h.Args {
		switch spec.Type {
		case "", "string", "number", "boolean":
		default:
			return Header{}, fmt.Errorf("workflow arg %q has unsupported type %q (want string, number, or boolean)", name, spec.Type)
		}
		if spec.Default != nil {
			t := spec.Type
			if t == "" {
				t = "string"
			}
			normDef, err := coerceValue(name, t, spec.Default)
			if err != nil {
				return Header{}, fmt.Errorf("workflow arg %q default value: %w", name, err)
			}
			if len(spec.Enum) > 0 {
				if err := checkEnum(name, t, normDef, spec.Enum); err != nil {
					return Header{}, fmt.Errorf("workflow arg %q default value: %w", name, err)
				}
			}
		}
	}
	return h, nil
}

// extractHeaderBlock scans past leading blank lines and // line comments to
// find an optional /* deepai-workflow ... */ header block.
func extractHeaderBlock(src string) (string, bool, error) {
	i := 0
	for i < len(src) {
		for i < len(src) && (src[i] == ' ' || src[i] == '\t' || src[i] == '\r' || src[i] == '\n') {
			i++
		}
		if strings.HasPrefix(src[i:], "//") {
			nl := strings.IndexByte(src[i:], '\n')
			if nl < 0 {
				return "", false, nil
			}
			i += nl + 1
			continue
		}
		if strings.HasPrefix(src[i:], headerOpenMarker) {
			after := i + len(headerOpenMarker)
			// Require whitespace or newline right after the marker.
			if after < len(src) && src[after] != ' ' && src[after] != '\t' && src[after] != '\r' && src[after] != '\n' {
				return "", false, nil
			}
			end := strings.Index(src[after:], "*/")
			if end < 0 {
				return "", false, fmt.Errorf("unterminated /* deepai-workflow header comment")
			}
			return strings.TrimSpace(src[after : after+end]), true, nil
		}
		// Reached executable code before any header block.
		return "", false, nil
	}
	return "", false, nil
}

// ResolveArgs validates raw CLI --arg key=value strings against header.Args,
// applies defaults and --dry-run, and returns the frozen JS globalThis.args map.
func ResolveArgs(header Header, rawArgs map[string]string, dryRun bool) (map[string]any, error) {
	resolved := make(map[string]any, len(header.Args)+1)

	// Reject unknown argument keys upfront.
	for k := range rawArgs {
		if _, ok := header.Args[k]; !ok {
			known := make([]string, 0, len(header.Args))
			for name := range header.Args {
				known = append(known, name)
			}
			slices.Sort(known)
			if len(known) == 0 {
				return nil, fmt.Errorf("unknown workflow argument %q (workflow declares no args)", k)
			}
			return nil, fmt.Errorf("unknown workflow argument %q (declared args: %s)", k, strings.Join(known, ", "))
		}
	}

	names := make([]string, 0, len(header.Args))
	for name := range header.Args {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		spec := header.Args[name]
		typ := spec.Type
		if typ == "" {
			typ = "string"
		}

		raw, provided := rawArgs[name]
		var val any
		var err error
		if provided {
			val, err = parseStringArg(name, typ, raw)
			if err != nil {
				return nil, err
			}
		} else if name == "dryRun" && dryRun && typ == "boolean" {
			val = true
		} else if spec.Default != nil {
			val, err = coerceValue(name, typ, spec.Default)
			if err != nil {
				return nil, err
			}
		} else if spec.Required {
			return nil, fmt.Errorf("missing required workflow argument %q", name)
		} else {
			continue
		}

		if len(spec.Enum) > 0 {
			if err := checkEnum(name, typ, val, spec.Enum); err != nil {
				return nil, err
			}
		}
		resolved[name] = val
	}

	if dryRun {
		if _, ok := resolved["dryRun"]; !ok {
			resolved["dryRun"] = true
		}
	}
	return resolved, nil
}

func parseStringArg(name, typ, raw string) (any, error) {
	switch typ {
	case "string":
		return raw, nil
	case "number":
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("workflow argument %q expects a number, got %q", name, raw)
		}
		return f, nil
	case "boolean":
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("workflow argument %q expects a boolean (true/false), got %q", name, raw)
		}
		return b, nil
	default:
		return nil, fmt.Errorf("unsupported argument type %q for %q", typ, name)
	}
}

func coerceValue(name, typ string, v any) (any, error) {
	switch typ {
	case "string":
		switch x := v.(type) {
		case string:
			return x, nil
		default:
			return fmt.Sprint(x), nil
		}
	case "number":
		switch x := v.(type) {
		case int:
			return float64(x), nil
		case int64:
			return float64(x), nil
		case uint64:
			return float64(x), nil
		case float64:
			if math.IsNaN(x) || math.IsInf(x, 0) {
				return nil, fmt.Errorf("workflow argument %q must be a finite number", name)
			}
			return x, nil
		case string:
			return parseStringArg(name, "number", x)
		default:
			return nil, fmt.Errorf("workflow argument %q expects a number, got %T", name, v)
		}
	case "boolean":
		switch x := v.(type) {
		case bool:
			return x, nil
		case string:
			return parseStringArg(name, "boolean", x)
		default:
			return nil, fmt.Errorf("workflow argument %q expects a boolean, got %T", name, v)
		}
	default:
		return nil, fmt.Errorf("unsupported argument type %q for %q", typ, name)
	}
}

func checkEnum(name, typ string, val any, enumVals []any) error {
	allowed := make([]string, 0, len(enumVals))
	for _, ev := range enumVals {
		norm, err := coerceValue(name, typ, ev)
		if err != nil {
			continue
		}
		allowed = append(allowed, fmt.Sprint(norm))
		if norm == val {
			return nil
		}
	}
	return fmt.Errorf("workflow argument %q value %v is not in enum [%s]", name, val, strings.Join(allowed, ", "))
}
