package capability_test

import (
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/capability"
)

const schemaJSON = `{
	"required": ["asset_id"],
	"properties": {
		"asset_id": {"type": "string", "pattern": "^[a-f0-9]{64}$"},
		"file": {"type": "string", "maxLength": 32},
		"count": {"type": "integer", "minimum": 1, "maximum": 10},
		"kind": {"type": "string", "enum": ["image", "video"]},
		"id": {"type": "string", "format": "uuid"}
	}
}`

func parse(t *testing.T) *capability.Schema {
	t.Helper()
	schema, err := capability.ParseSchema(schemaJSON)
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestValidateClaims(t *testing.T) {
	schema := parse(t)
	valid := map[string]any{
		"asset_id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"file":     "original.png",
		"count":    float64(4),
		"kind":     "image",
		"id":       "123e4567-e89b-12d3-a456-426614174000",
	}
	if err := capability.ValidateClaims(schema, valid); err != nil {
		t.Fatalf("valid claims: %v", err)
	}

	cases := map[string]map[string]any{
		"missing required": {},
		"unknown claim":    {"asset_id": valid["asset_id"], "extra": true},
		"bad pattern":      {"asset_id": "nope"},
		"wrong type":       {"asset_id": float64(1)},
		"too long":         {"asset_id": valid["asset_id"], "file": "this-file-name-is-far-too-long-to-fit"},
		"below minimum":    {"asset_id": valid["asset_id"], "count": float64(0)},
		"above maximum":    {"asset_id": valid["asset_id"], "count": float64(11)},
		"fractional":       {"asset_id": valid["asset_id"], "count": 1.5},
		"bad enum":         {"asset_id": valid["asset_id"], "kind": "audio"},
		"bad uuid":         {"asset_id": valid["asset_id"], "id": "zzzzzzzz-zzzz-zzzz-zzzz-zzzzzzzzzzzz"},
		"uuid no hyphens":  {"asset_id": valid["asset_id"], "id": "123e4567e89b12d3a456426614174000"},
		"reserved claim":   {"asset_id": valid["asset_id"], "iss": "x"},
	}
	for name, claims := range cases {
		t.Run(name, func(t *testing.T) {
			if err := capability.ValidateClaims(schema, claims); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestSchemaValidation(t *testing.T) {
	cases := map[string]string{
		"not json":             `{`,
		"no properties":        `{"required":[],"properties":{}}`,
		"required undeclared":  `{"required":["x"],"properties":{}}`,
		"reserved name":        `{"properties":{"sub":{"type":"string"}}}`,
		"bad type":             `{"properties":{"x":{"type":"array"}}}`,
		"bad pattern":          `{"properties":{"x":{"type":"string","pattern":"["}}}`,
		"min exceeds max":      `{"properties":{"x":{"type":"integer","minimum":2,"maximum":1}}}`,
		"bad enum type":        `{"properties":{"x":{"type":"integer","enum":["a"]}}}`,
		"unknown schema key":   `{"properties":{"x":{"type":"string"}},"additionalProperties":false}`,
		"unknown property key": `{"properties":{"x":{"type":"string","maxLenght":5}}}`,
		"trailing value":       `{"properties":{"x":{"type":"string"}}}{}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := capability.ParseSchema(raw); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}
