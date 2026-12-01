package outputcontract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
)

// ValidateOutputJSON checks an emitted public JSON payload against the embedded
// closed schema registry.
func ValidateOutputJSON(id string, body []byte) error {
	return validateOutputJSONWithMap(defaultRegistry().schemas, id, body)
}

// ValidateOutputJSON checks an emitted public JSON payload against this
// SchemaDocument.
func (doc SchemaDocument) ValidateOutputJSON(id string, body []byte) error {
	schemas := make(map[string]OutputSchemaNode, len(doc.Schemas))
	for _, schema := range doc.Schemas {
		schemas[schema.ID] = schema.Root
	}
	return validateOutputJSONWithMap(schemas, id, body)
}

// ValidateDocument verifies that a SchemaDocument is self-contained and well-formed.
func ValidateDocument(doc SchemaDocument) error {
	if doc.SchemaVersion != 1 {
		return fmt.Errorf("unsupported schema_version %d (want 1)", doc.SchemaVersion)
	}
	if len(doc.Schemas) == 0 {
		return fmt.Errorf("schema document declares no schemas")
	}
	known := make(map[string]bool, len(doc.Schemas))
	for _, schema := range doc.Schemas {
		if strings.TrimSpace(schema.ID) == "" {
			return fmt.Errorf("schema entry has empty id")
		}
		if known[schema.ID] {
			return fmt.Errorf("duplicate schema id %q", schema.ID)
		}
		known[schema.ID] = true
	}
	for _, schema := range doc.Schemas {
		if err := validateSchemaNode(schema.Root, known, schema.ID); err != nil {
			return err
		}
	}
	return nil
}

func validateSchemaNode(node OutputSchemaNode, known map[string]bool, path string) error {
	if node.Ref != "" {
		if node.Type != "" || len(node.Enum) > 0 || len(node.Properties) > 0 || node.Items != nil || node.AdditionalProperties != nil {
			return fmt.Errorf("%s: ref node %q cannot also declare type/constraints", path, node.Ref)
		}
		if !known[node.Ref] {
			return fmt.Errorf("%s: unresolved schema ref %q", path, node.Ref)
		}
		return nil
	}
	switch node.Type {
	case OutputSchemaObject:
		if len(node.Enum) > 0 || node.Items != nil {
			return fmt.Errorf("%s: object node cannot declare enum or items", path)
		}
		seen := make(map[string]bool, len(node.Properties))
		for _, prop := range node.Properties {
			if strings.TrimSpace(prop.Name) == "" {
				return fmt.Errorf("%s: property has empty name", path)
			}
			if seen[prop.Name] {
				return fmt.Errorf("%s: duplicate property %q", path, prop.Name)
			}
			seen[prop.Name] = true
			if err := validateSchemaNode(prop.Schema, known, path+"."+prop.Name); err != nil {
				return err
			}
		}
		if node.AdditionalProperties != nil {
			if err := validateSchemaNode(*node.AdditionalProperties, known, path+".*"); err != nil {
				return err
			}
		}
	case OutputSchemaArray:
		if node.Items == nil {
			return fmt.Errorf("%s: array node must declare items", path)
		}
		if len(node.Enum) > 0 || len(node.Properties) > 0 || node.AdditionalProperties != nil {
			return fmt.Errorf("%s: array node cannot declare enum, properties, or additional_properties", path)
		}
		return validateSchemaNode(*node.Items, known, path+"[]")
	case OutputSchemaString:
		if len(node.Properties) > 0 || node.Items != nil || node.AdditionalProperties != nil {
			return fmt.Errorf("%s: string node cannot declare properties, items, or additional_properties", path)
		}
	case OutputSchemaBoolean, OutputSchemaInteger, OutputSchemaNumber:
		if len(node.Enum) > 0 || len(node.Properties) > 0 || node.Items != nil || node.AdditionalProperties != nil {
			return fmt.Errorf("%s: %s node cannot declare enum, properties, items, or additional_properties", path, node.Type)
		}
	default:
		return fmt.Errorf("%s: unknown schema type %q", path, node.Type)
	}
	return nil
}

func validateOutputJSONWithMap(schemas map[string]OutputSchemaNode, id string, body []byte) error {
	root, ok := schemas[id]
	if !ok {
		return fmt.Errorf("unknown output schema %q", id)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return fmt.Errorf("decode output %s: %w", id, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return fmt.Errorf("decode output %s: trailing JSON values", id)
		}
		return fmt.Errorf("decode output %s trailing data: %w", id, err)
	}
	return validateOutputValue(root, value, schemas, "$", map[string]bool{})
}

func validateOutputValue(node OutputSchemaNode, value any, schemas map[string]OutputSchemaNode, path string, resolving map[string]bool) error {
	if value == nil && node.Nullable {
		return nil
	}
	if node.Ref != "" {
		target, ok := schemas[node.Ref]
		if !ok {
			return fmt.Errorf("%s: unresolved schema ref %q", path, node.Ref)
		}
		if resolving[node.Ref] {
			// Recursive references are valid; values still make structural
			// progress before they can revisit this branch.
			return validateOutputValue(target, value, schemas, path, map[string]bool{})
		}
		next := make(map[string]bool, len(resolving)+1)
		for key, active := range resolving {
			next[key] = active
		}
		next[node.Ref] = true
		return validateOutputValue(target, value, schemas, path, next)
	}
	switch node.Type {
	case OutputSchemaObject:
		object, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: expected object, got %T", path, value)
		}
		properties := make(map[string]OutputSchemaProperty, len(node.Properties))
		for _, property := range node.Properties {
			properties[property.Name] = property
			child, present := object[property.Name]
			if property.Required && !present {
				return fmt.Errorf("%s: missing required property %q", path, property.Name)
			}
			if present {
				if err := validateOutputValue(property.Schema, child, schemas, path+"."+property.Name, resolving); err != nil {
					return err
				}
			}
		}
		for name, child := range object {
			if _, known := properties[name]; known {
				continue
			}
			if node.AdditionalProperties == nil {
				return fmt.Errorf("%s: undeclared property %q", path, name)
			}
			if err := validateOutputValue(*node.AdditionalProperties, child, schemas, path+"."+name, resolving); err != nil {
				return err
			}
		}
	case OutputSchemaArray:
		items, ok := value.([]any)
		if !ok {
			return fmt.Errorf("%s: expected array, got %T", path, value)
		}
		for index, item := range items {
			if err := validateOutputValue(*node.Items, item, schemas, fmt.Sprintf("%s[%d]", path, index), resolving); err != nil {
				return err
			}
		}
	case OutputSchemaString:
		text, ok := value.(string)
		if !ok {
			return fmt.Errorf("%s: expected string, got %T", path, value)
		}
		if len(node.Enum) > 0 && !slices.Contains(node.Enum, text) {
			return fmt.Errorf("%s: value %q is not in enum [%s]", path, text, strings.Join(node.Enum, ", "))
		}
	case OutputSchemaBoolean:
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("%s: expected boolean, got %T", path, value)
		}
	case OutputSchemaInteger:
		number, ok := value.(json.Number)
		if !ok {
			return fmt.Errorf("%s: expected integer, got %T", path, value)
		}
		if _, err := number.Int64(); err != nil {
			return fmt.Errorf("%s: expected integer, got %s", path, number)
		}
	case OutputSchemaNumber:
		if _, ok := value.(json.Number); !ok {
			return fmt.Errorf("%s: expected number, got %T", path, value)
		}
	default:
		return fmt.Errorf("%s: unknown schema type %q", path, node.Type)
	}
	return nil
}
