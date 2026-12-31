package schematest

import (
	"strings"
	"testing"
)

func check(t *testing.T, schema, doc string) error {
	t.Helper()
	s, err := Parse([]byte(schema))
	if err != nil {
		t.Fatal(err)
	}
	return NewLoader(t.TempDir()).ValidateSchema(s, []byte(doc))
}

func TestKeywords(t *testing.T) {
	cases := []struct {
		name, schema, doc, wantErr string // wantErr "" = valid
	}{
		{"type ok", `{"type":"string"}`, `"x"`, ""},
		{"type bad", `{"type":"string"}`, `1`, "type"},
		{"type union null", `{"type":["integer","null"]}`, `null`, ""},
		{"integer rejects fraction", `{"type":"integer"}`, `1.5`, "type"},
		{"integer accepts 2.0", `{"type":"integer"}`, `2.0`, ""},
		{"number accepts int", `{"type":"number"}`, `3`, ""},
		{"enum", `{"enum":["a","b"]}`, `"c"`, "enum"},
		{"enum with null", `{"type":["string","null"],"enum":["a",null]}`, `null`, ""},
		{"const", `{"const":"x"}`, `"y"`, "const"},
		{"required", `{"type":"object","required":["a"]}`, `{}`, `missing required property "a"`},
		{"additionalProperties false", `{"type":"object","properties":{"a":{}},"additionalProperties":false}`, `{"a":1,"b":2}`, `"b" not allowed`},
		{"additionalProperties schema", `{"type":"object","additionalProperties":{"type":"string"}}`, `{"a":1}`, "type"},
		{"items", `{"type":"array","items":{"type":"integer"}}`, `[1,"x"]`, "[1]"},
		{"minItems", `{"minItems":1}`, `[]`, "minItems"},
		{"maxItems", `{"maxItems":1}`, `[1,2]`, "maxItems"},
		{"uniqueItems", `{"uniqueItems":true}`, `["a","a"]`, "uniqueItems"},
		{"minimum", `{"minimum":1}`, `0`, "minimum"},
		{"maximum", `{"maximum":1}`, `2`, "maximum"},
		{"maxLength", `{"maxLength":2}`, `"abc"`, "maxLength"},
		{"pattern", `{"pattern":"^[a-f0-9]{4}$"}`, `"xyz"`, "pattern"},
		{"pattern only applies to strings", `{"type":["string","null"],"pattern":"^a$"}`, `null`, ""},
		{"anyOf ok", `{"anyOf":[{"type":"string"},{"type":"integer"}]}`, `1`, ""},
		{"anyOf none", `{"anyOf":[{"type":"string"},{"type":"integer"}]}`, `true`, "anyOf"},
		{"allOf", `{"allOf":[{"type":"object"},{"required":["a"]}]}`, `{}`, "required"},
		{"not", `{"not":{"required":["a"]}}`, `{"a":1}`, "not"},
		{"if/then", `{"if":{"properties":{"k":{"const":1}},"required":["k"]},"then":{"required":["x"]}}`, `{"k":1}`, "required"},
		{"if/else", `{"if":{"properties":{"k":{"const":1}},"required":["k"]},"else":{"not":{"required":["x"]}}}`, `{"x":1}`, "not"},
		{"if/then not taken", `{"if":{"properties":{"k":{"const":1}},"required":["k"]},"then":{"required":["x"]}}`, `{"k":2}`, ""},
		{"local $ref", `{"$defs":{"s":{"type":"string"}},"properties":{"a":{"$ref":"#/$defs/s"}}}`, `{"a":1}`, "type"},
		{"annotations ignored", `{"$schema":"x","title":"t","description":"d","default":1,"deprecated":true,"type":"object"}`, `{}`, ""},
		{"unsupported keyword fails loud", `{"oneOf":[{"type":"string"}]}`, `"x"`, `unsupported keyword "oneOf"`},
		{"unsupported format fails loud", `{"type":"string","format":"date-time"}`, `"x"`, `unsupported keyword "format"`},
		{"all errors reported", `{"required":["a","b"]}`, `{}`, "2 schema violation"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := check(t, c.schema, c.doc)
			switch {
			case c.wantErr == "" && err != nil:
				t.Fatalf("want valid, got %v", err)
			case c.wantErr != "" && err == nil:
				t.Fatalf("want error containing %q, got none", c.wantErr)
			case c.wantErr != "" && !strings.Contains(err.Error(), c.wantErr):
				t.Fatalf("want error containing %q, got %v", c.wantErr, err)
			}
		})
	}
}

func TestNotJSON(t *testing.T) {
	if err := check(t, `{}`, `{`); err == nil {
		t.Fatal("want error")
	}
}
