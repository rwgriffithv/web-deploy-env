// Package capability defines the flat claim-schema subset shared by auth,
// media, and other resource services. It validates data; it does not issue
// tokens or make authorization decisions.
package capability

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	MaxClaimBytes      = 4096
	MaxClaimProperties = 32
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// scope is intentionally not reserved here: capability custom claims live in
// the nested claims object, so resource contracts may define a scoped "scope"
// claim (for example message_group_manage) without colliding with the JWT
// envelope's top-level scope field.
var reservedClaims = map[string]struct{}{
	"iss": {}, "sub": {}, "aud": {}, "exp": {}, "nbf": {}, "iat": {}, "jti": {},
	"client_id": {}, "sid": {}, "purpose": {}, "token_use": {},
	"typ": {}, "alg": {}, "kid": {},
}

type Property struct {
	Type      string   `json:"type"`
	Enum      []any    `json:"enum,omitempty"`
	Minimum   *float64 `json:"minimum,omitempty"`
	Maximum   *float64 `json:"maximum,omitempty"`
	MinLength *int     `json:"minLength,omitempty"`
	MaxLength *int     `json:"maxLength,omitempty"`
	Pattern   *string  `json:"pattern,omitempty"`
	Format    *string  `json:"format,omitempty"`
}

type Schema struct {
	Required   []string            `json:"required"`
	Properties map[string]Property `json:"properties"`
}

func ParseSchema(raw string) (*Schema, error) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var schema Schema
	if err := decoder.Decode(&schema); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("claim schema must contain exactly one JSON value")
	}
	if err := ValidateSchema(&schema); err != nil {
		return nil, err
	}
	return &schema, nil
}

func ValidateSchema(schema *Schema) error {
	if schema == nil || len(schema.Properties) == 0 || len(schema.Properties) > MaxClaimProperties {
		return fmt.Errorf("claim schema must define 1-%d properties", MaxClaimProperties)
	}
	for _, required := range schema.Required {
		if _, ok := schema.Properties[required]; !ok {
			return fmt.Errorf("required claim %q is not declared", required)
		}
	}
	for name, property := range schema.Properties {
		if _, reserved := reservedClaims[name]; reserved {
			return fmt.Errorf("claim %q is reserved", name)
		}
		if name == "" || len(name) > 64 {
			return fmt.Errorf("invalid claim name %q", name)
		}
		if err := validateProperty(property); err != nil {
			return fmt.Errorf("claim %q: %w", name, err)
		}
	}
	return nil
}

func validateProperty(property Property) error {
	switch property.Type {
	case "string", "integer", "number", "boolean":
	default:
		return fmt.Errorf("unsupported type %q", property.Type)
	}
	if property.Pattern != nil {
		if property.Type != "string" {
			return fmt.Errorf("pattern requires a string")
		}
		if _, err := regexp.Compile(*property.Pattern); err != nil {
			return fmt.Errorf("invalid pattern: %w", err)
		}
	}
	if property.Format != nil {
		switch *property.Format {
		case "uuid", "date-time", "uri":
		default:
			return fmt.Errorf("unsupported format %q", *property.Format)
		}
	}
	if property.MinLength != nil && property.MaxLength != nil && *property.MinLength > *property.MaxLength {
		return fmt.Errorf("minLength exceeds maxLength")
	}
	if property.Minimum != nil && property.Maximum != nil && *property.Minimum > *property.Maximum {
		return fmt.Errorf("minimum exceeds maximum")
	}
	for _, value := range property.Enum {
		if err := checkType(property.Type, value); err != nil {
			return err
		}
	}
	return nil
}

func ValidateClaims(schema *Schema, claims map[string]any) error {
	if len(claims) > MaxClaimProperties {
		return fmt.Errorf("too many claims")
	}
	encoded, err := json.Marshal(claims)
	if err != nil {
		return err
	}
	if len(encoded) > MaxClaimBytes {
		return fmt.Errorf("claims exceed %d bytes", MaxClaimBytes)
	}
	required := map[string]struct{}{}
	for _, name := range schema.Required {
		required[name] = struct{}{}
	}
	for name, value := range claims {
		if _, reserved := reservedClaims[name]; reserved {
			return fmt.Errorf("claim %q is reserved", name)
		}
		property, ok := schema.Properties[name]
		if !ok {
			return fmt.Errorf("unknown claim %q", name)
		}
		if err := validateValue(name, property, value); err != nil {
			return err
		}
		delete(required, name)
	}
	for name := range required {
		return fmt.Errorf("missing required claim %q", name)
	}
	return nil
}

func validateValue(name string, property Property, value any) error {
	if err := checkType(property.Type, value); err != nil {
		return fmt.Errorf("claim %q: %w", name, err)
	}
	if len(property.Enum) > 0 {
		matched := false
		for _, candidate := range property.Enum {
			if equalJSON(value, candidate) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("claim %q is not in the allowed set", name)
		}
	}
	switch typed := value.(type) {
	case float64:
		if property.Minimum != nil && typed < *property.Minimum {
			return fmt.Errorf("claim %q is below minimum", name)
		}
		if property.Maximum != nil && typed > *property.Maximum {
			return fmt.Errorf("claim %q is above maximum", name)
		}
	case string:
		if property.MinLength != nil && len(typed) < *property.MinLength {
			return fmt.Errorf("claim %q is too short", name)
		}
		if property.MaxLength != nil && len(typed) > *property.MaxLength {
			return fmt.Errorf("claim %q is too long", name)
		}
		if property.Pattern != nil {
			pattern, err := regexp.Compile(*property.Pattern)
			if err != nil || !pattern.MatchString(typed) {
				return fmt.Errorf("claim %q does not match the pattern", name)
			}
		}
		if property.Format != nil {
			switch *property.Format {
			case "uuid":
				if !uuidPattern.MatchString(typed) {
					return fmt.Errorf("claim %q is not a UUID", name)
				}
			case "date-time":
				if _, err := time.Parse(time.RFC3339, typed); err != nil {
					return fmt.Errorf("claim %q is not a date-time", name)
				}
			case "uri":
				parsed, err := url.Parse(typed)
				if err != nil || parsed.Scheme == "" {
					return fmt.Errorf("claim %q is not a URI", name)
				}
			}
		}
	}
	return nil
}

func checkType(kind string, value any) error {
	switch kind {
	case "string":
		if _, ok := value.(string); !ok {
			return fmt.Errorf("expected string")
		}
	case "integer":
		number, ok := value.(float64)
		if !ok || math.Trunc(number) != number {
			return fmt.Errorf("expected integer")
		}
	case "number":
		if _, ok := value.(float64); !ok {
			return fmt.Errorf("expected number")
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("expected boolean")
		}
	}
	return nil
}

func equalJSON(a, b any) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}
