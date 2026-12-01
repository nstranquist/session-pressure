// Package outputcontract is the producer-owned source of truth for
// session-pressure JSON output schemas and runtime contract validation.
package outputcontract

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
)

//go:embed schemas.json
var embeddedSchemasJSON []byte

// OutputSchemaType is the closed set of JSON result types supported by every
// output schema. Objects are closed unless they declare a typed
// additional_properties schema.
type OutputSchemaType string

const (
	OutputSchemaObject  OutputSchemaType = "object"
	OutputSchemaArray   OutputSchemaType = "array"
	OutputSchemaString  OutputSchemaType = "string"
	OutputSchemaBoolean OutputSchemaType = "boolean"
	OutputSchemaInteger OutputSchemaType = "integer"
	OutputSchemaNumber  OutputSchemaType = "number"
)

// SchemaDocument is the canonical embedded schema collection owned by
// session-pressure.
type SchemaDocument struct {
	SchemaVersion int            `json:"schema_version"`
	Schemas       []OutputSchema `json:"schemas"`
}

// OutputSchema is a named, versioned public result contract.
type OutputSchema struct {
	ID          string           `json:"id"`
	Description string           `json:"description"`
	Root        OutputSchemaNode `json:"root"`
}

// OutputSchemaNode is a recursive, fully typed schema expression. A node is
// either a ref or one concrete type.
type OutputSchemaNode struct {
	Ref                  string                 `json:"ref,omitempty"`
	Type                 OutputSchemaType       `json:"type,omitempty"`
	Description          string                 `json:"description,omitempty"`
	Nullable             bool                   `json:"nullable,omitempty"`
	Enum                 []string               `json:"enum,omitempty"`
	Properties           []OutputSchemaProperty `json:"properties,omitempty"`
	Items                *OutputSchemaNode      `json:"items,omitempty"`
	AdditionalProperties *OutputSchemaNode      `json:"additional_properties,omitempty"`
}

// OutputSchemaProperty is one ordered object property.
type OutputSchemaProperty struct {
	Name     string           `json:"name"`
	Required bool             `json:"required,omitempty"`
	Schema   OutputSchemaNode `json:"schema"`
}

type embeddedRegistry struct {
	doc     SchemaDocument
	schemas map[string]OutputSchemaNode
	sha256  string
}

var (
	registryOnce sync.Once
	registryData embeddedRegistry
)

func defaultRegistry() *embeddedRegistry {
	registryOnce.Do(func() {
		var doc SchemaDocument
		dec := json.NewDecoder(bytes.NewReader(embeddedSchemasJSON))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&doc); err != nil {
			panic(fmt.Sprintf("outputcontract: decode embedded schemas.json: %v", err))
		}
		if err := ValidateDocument(doc); err != nil {
			panic(fmt.Sprintf("outputcontract: invalid embedded schemas.json: %v", err))
		}
		digest, err := CanonicalSHA256(doc)
		if err != nil {
			panic(fmt.Sprintf("outputcontract: hash embedded schemas.json: %v", err))
		}
		schemas := make(map[string]OutputSchemaNode, len(doc.Schemas))
		for _, schema := range doc.Schemas {
			schemas[schema.ID] = schema.Root
		}
		registryData = embeddedRegistry{
			doc:     doc,
			schemas: schemas,
			sha256:  digest,
		}
	})
	return &registryData
}

// RawJSON returns a copy of the embedded canonical schemas.json bytes.
func RawJSON() []byte {
	return bytes.Clone(embeddedSchemasJSON)
}

// Document returns a defensive deep copy of the embedded SchemaDocument.
func Document() SchemaDocument {
	return cloneDocument(defaultRegistry().doc)
}

// CanonicalJSON encodes a SchemaDocument into deterministic compact JSON bytes.
func CanonicalJSON(doc SchemaDocument) ([]byte, error) {
	normalized := doc
	if normalized.Schemas == nil {
		normalized.Schemas = []OutputSchema{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(normalized); err != nil {
		return nil, fmt.Errorf("marshal canonical output schema document: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// CanonicalSHA256 returns the lowercase hex SHA-256 digest of CanonicalJSON(doc).
func CanonicalSHA256(doc SchemaDocument) (string, error) {
	body, err := CanonicalJSON(doc)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

// SchemaSHA256 returns the canonical SHA-256 digest of the embedded document.
func SchemaSHA256() string {
	return defaultRegistry().sha256
}

func cloneDocument(doc SchemaDocument) SchemaDocument {
	out := SchemaDocument{
		SchemaVersion: doc.SchemaVersion,
		Schemas:       make([]OutputSchema, len(doc.Schemas)),
	}
	for i, schema := range doc.Schemas {
		out.Schemas[i] = OutputSchema{
			ID:          schema.ID,
			Description: schema.Description,
			Root:        cloneSchemaNode(schema.Root),
		}
	}
	return out
}

func cloneSchemaNode(node OutputSchemaNode) OutputSchemaNode {
	clone := node
	clone.Enum = slices.Clone(node.Enum)
	if len(node.Properties) > 0 {
		clone.Properties = make([]OutputSchemaProperty, len(node.Properties))
		for i, property := range node.Properties {
			clone.Properties[i] = OutputSchemaProperty{
				Name:     property.Name,
				Required: property.Required,
				Schema:   cloneSchemaNode(property.Schema),
			}
		}
	} else {
		clone.Properties = nil
	}
	if node.Items != nil {
		items := cloneSchemaNode(*node.Items)
		clone.Items = &items
	}
	if node.AdditionalProperties != nil {
		additional := cloneSchemaNode(*node.AdditionalProperties)
		clone.AdditionalProperties = &additional
	}
	return clone
}
