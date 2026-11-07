package harness

import (
	"encoding/json"
	"fmt"
	"github.com/google/jsonschema-go/jsonschema"
	"math"
)

// ToolSchema preserves the server's JSON Schema, including nested inputs.
// ConfigSchema remains the small local configuration form schema.
type ToolSchema json.RawMessage

func (s ToolSchema) MarshalJSON() ([]byte, error) {
	if len(s) == 0 {
		return []byte(`{"type":"object"}`), nil
	}
	return s, nil
}
func (s *ToolSchema) UnmarshalJSON(b []byte) error { *s = append((*s)[:0], b...); return nil }
func toolSchema(v any) ToolSchema                  { b, _ := json.Marshal(v); return b }
func (s ToolSchema) resolved() (*jsonschema.Resolved, error) {
	var schema jsonschema.Schema
	if err := json.Unmarshal(s, &schema); err != nil {
		return nil, err
	}
	if schema.Type != "object" {
		return nil, fmt.Errorf("tool input schema must be object")
	}
	return schema.Resolve(nil) // Remote $ref loading is disabled.
}
func (s ToolSchema) Check() error { _, err := s.resolved(); return err }
func (s ToolSchema) Validate(args map[string]any, required bool) error {
	// Keep exact integer normalization for our existing flat business tools.
	var flat Schema
	if DecodeStrict(s, &flat) == nil && flat.Check() == nil {
		return flat.Validate(args, required)
	}
	schema, err := s.resolved()
	if err != nil {
		return err
	}
	normalized, err := validationNumbers(args)
	if err != nil {
		return err
	}
	return schema.Validate(normalized)
}

// jsonschema-go reflects json.Number as a string; normalize a validation-only copy.
// Preserve original JSON number spelling and precision on the MCP wire.
func validationNumbers(v any) (any, error) {
	switch x := v.(type) {
	case json.Number:
		n, ok := numericValue(x)
		if !ok {
			return nil, fmt.Errorf("invalid number")
		}
		if n.IsInt() {
			if !n.Num().IsInt64() {
				return nil, fmt.Errorf("integer exceeds int64; encode identifiers as strings")
			}
			return n.Num().Int64(), nil
		}
		f, e := x.Float64()
		if e != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, fmt.Errorf("number outside supported range")
		}
		return f, nil
	case map[string]any:
		out := map[string]any{}
		for k, a := range x {
			n, e := validationNumbers(a)
			if e != nil {
				return nil, e
			}
			out[k] = n
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, a := range x {
			n, e := validationNumbers(a)
			if e != nil {
				return nil, e
			}
			out[i] = n
		}
		return out, nil
	default:
		return v, nil
	}
}
