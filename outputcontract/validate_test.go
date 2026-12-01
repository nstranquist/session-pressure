package outputcontract

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

func TestEmbeddedDocumentValid(t *testing.T) {
	doc := Document()
	if doc.SchemaVersion != 1 {
		t.Fatalf("SchemaVersion = %d, want 1", doc.SchemaVersion)
	}
	if len(doc.Schemas) != 198 {
		t.Fatalf("len(Schemas) = %d, want 198", len(doc.Schemas))
	}
	if err := ValidateDocument(doc); err != nil {
		t.Fatalf("ValidateDocument(Document()) failed: %v", err)
	}
}

func TestRawJSONAndDocumentImmutability(t *testing.T) {
	raw1 := RawJSON()
	if len(raw1) == 0 {
		t.Fatal("RawJSON returned empty slice")
	}
	raw1[0] = 'X'
	raw2 := RawJSON()
	if raw2[0] != '{' {
		t.Fatalf("RawJSON mutation leaked into embedded bytes: first byte = %q", raw2[0])
	}

	doc1 := Document()
	origID := doc1.Schemas[0].ID
	doc1.Schemas[0].ID = "mutated.id"
	doc1.Schemas[0].Root.Properties[0].Name = "mutated_prop"

	doc2 := Document()
	if doc2.Schemas[0].ID != origID {
		t.Fatalf("Document mutation leaked: got %q, want %q", doc2.Schemas[0].ID, origID)
	}
	if doc2.Schemas[0].Root.Properties[0].Name == "mutated_prop" {
		t.Fatal("Document property mutation leaked")
	}
}

func TestCanonicalSHA256Deterministic(t *testing.T) {
	sha := SchemaSHA256()
	if len(sha) != 64 {
		t.Fatalf("SchemaSHA256 len = %d, want 64 (%q)", len(sha), sha)
	}
	if _, err := hex.DecodeString(sha); err != nil || sha != strings.ToLower(sha) {
		t.Fatalf("SchemaSHA256 is not lowercase hex: %q", sha)
	}

	doc := Document()
	computed, err := CanonicalSHA256(doc)
	if err != nil {
		t.Fatalf("CanonicalSHA256: %v", err)
	}
	if computed != sha {
		t.Fatalf("CanonicalSHA256(Document()) = %s, want %s", computed, sha)
	}

	// Mutating a schema must change the canonical digest.
	mutated := Document()
	mutated.Schemas[0].Root.Properties = append(mutated.Schemas[0].Root.Properties, OutputSchemaProperty{
		Name:   "extra_property",
		Schema: OutputSchemaNode{Type: OutputSchemaString},
	})
	mutatedSHA, err := CanonicalSHA256(mutated)
	if err != nil {
		t.Fatalf("CanonicalSHA256(mutated): %v", err)
	}
	if mutatedSHA == sha {
		t.Fatal("CanonicalSHA256 did not change after schema mutation")
	}

	// Empty nil vs non-nil Schemas slice normalizes identically.
	a, err := CanonicalJSON(SchemaDocument{SchemaVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	b, err := CanonicalJSON(SchemaDocument{SchemaVersion: 1, Schemas: []OutputSchema{}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("CanonicalJSON nil vs empty schemas mismatch: %s vs %s", a, b)
	}
}

func TestValidateOutputJSON(t *testing.T) {
	if err := ValidateOutputJSON("nicos.session.pressure-result.v1", []byte(`{"ok":true,"action":"doctor"}`)); err != nil {
		t.Fatalf("valid envelope rejected: %v", err)
	}
	if err := ValidateOutputJSON("nicos.session.pressure-io-result.v1", []byte(`{"ok":true,"action":"io.health","output_scope":"compact"}`)); err != nil {
		t.Fatalf("valid io envelope rejected: %v", err)
	}

	cases := []struct {
		name    string
		id      string
		body    string
		wantSub string
	}{
		{name: "unknown_schema", id: "not.a.schema", body: `{"ok":true,"action":"doctor"}`, wantSub: "unknown output schema"},
		{name: "invalid_json", id: "nicos.session.pressure-result.v1", body: `{`, wantSub: "decode output"},
		{name: "trailing_json", id: "nicos.session.pressure-result.v1", body: `{"ok":true,"action":"doctor"}{"ok":true}`, wantSub: "trailing JSON values"},
		{name: "missing_required", id: "nicos.session.pressure-result.v1", body: `{"action":"doctor"}`, wantSub: `missing required property "ok"`},
		{name: "wrong_bool_type", id: "nicos.session.pressure-result.v1", body: `{"ok":"yes","action":"doctor"}`, wantSub: "expected boolean"},
		{name: "undeclared_property", id: "nicos.session.pressure-result.v1", body: `{"ok":true,"action":"doctor","bogus_field":1}`, wantSub: `undeclared property "bogus_field"`},
		{name: "invalid_enum", id: "nicos.session.pressure-result.v1", body: `{"ok":true,"action":"doctor","output_scope":"invalid_scope"}`, wantSub: "is not in enum"},
		{name: "non_nullable_null", id: "nicos.session.pressure-result.v1", body: `{"ok":true,"action":null}`, wantSub: "expected string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateOutputJSON(tc.id, []byte(tc.body))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestValidateOutputJSONCustomDocumentTypes(t *testing.T) {
	doc := SchemaDocument{
		SchemaVersion: 1,
		Schemas: []OutputSchema{
			{
				ID:          "test.node.v1",
				Description: "Recursive node test schema",
				Root: OutputSchemaNode{
					Type: OutputSchemaObject,
					Properties: []OutputSchemaProperty{
						{Name: "count", Required: true, Schema: OutputSchemaNode{Type: OutputSchemaInteger}},
						{Name: "ratio", Schema: OutputSchemaNode{Type: OutputSchemaNumber}},
						{Name: "tags", Schema: OutputSchemaNode{Type: OutputSchemaArray, Items: &OutputSchemaNode{Type: OutputSchemaString}}},
						{Name: "note", Schema: OutputSchemaNode{Type: OutputSchemaString, Nullable: true}},
						{Name: "meta", Schema: OutputSchemaNode{Type: OutputSchemaObject, AdditionalProperties: &OutputSchemaNode{Type: OutputSchemaInteger}}},
						{Name: "child", Schema: OutputSchemaNode{Ref: "test.node.v1"}},
					},
				},
			},
		},
	}
	if err := ValidateDocument(doc); err != nil {
		t.Fatalf("ValidateDocument: %v", err)
	}
	valid := `{"count":3,"ratio":1.5,"tags":["a","b"],"note":null,"meta":{"x":1,"y":2},"child":{"count":0}}`
	if err := doc.ValidateOutputJSON("test.node.v1", []byte(valid)); err != nil {
		t.Fatalf("valid payload rejected: %v", err)
	}
	if err := doc.ValidateOutputJSON("test.node.v1", []byte(`{"count":1.5}`)); err == nil || !strings.Contains(err.Error(), "expected integer") {
		t.Fatalf("float for integer should fail, got: %v", err)
	}
	if err := doc.ValidateOutputJSON("test.node.v1", []byte(`{"count":1,"meta":{"x":"bad"}}`)); err == nil || !strings.Contains(err.Error(), "expected integer") {
		t.Fatalf("bad additional_properties value should fail, got: %v", err)
	}
	if err := doc.ValidateOutputJSON("test.node.v1", []byte(`{"count":1,"tags":[123]}`)); err == nil || !strings.Contains(err.Error(), "$.tags[0]") {
		t.Fatalf("bad array item should fail with path, got: %v", err)
	}
}
