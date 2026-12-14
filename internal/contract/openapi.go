// Package contract compares versioned OpenAPI request schemas.
package contract

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

const resource = "https://docreview.invalid/openapi.json"

const (
	maxOperations      = 4096
	maxFieldsPerSchema = 2048
	maxExpandedFields  = 64 << 10
	maxReferenceSteps  = 1 << 20
	maxSchemaPathBytes = 16 << 20
)

type parseBudget struct {
	ctx            context.Context
	fields         int
	referenceSteps int
	pathBytes      int
}

func (b *parseBudget) chargePath(bytes int) error {
	b.pathBytes += bytes
	if b.pathBytes > maxSchemaPathBytes {
		return fmt.Errorf("OpenAPI exceeds the limit of %d bytes of expanded schema paths", maxSchemaPathBytes)
	}
	return b.ctx.Err()
}

var methods = []string{"get", "post", "put", "patch", "delete", "head", "options", "trace"}

type Document struct {
	Operations map[string]*Operation
	raw        map[string]any
	compiler   *jsonschema.Compiler
	cache      map[string]*jsonschema.Schema
}

type Operation struct {
	Key         string
	Method      string
	Path        string
	ID          string
	Summary     string
	Pointer     string
	Definition  string
	Fields      map[string]Field
	BodyExample map[string]any
	hasJSONBody bool
}

type Field struct {
	Type        string
	Required    bool
	Pointer     string
	Definition  string
	Constraint  []any
	Sample      any
	HasSample   bool
	replacement string
	shape       map[string]any
}

type Change struct {
	Replacement string `json:"replacement,omitempty"`
	Operation   string `json:"operation"`
	Pointer     string `json:"pointer"`
	Field       string `json:"field"`
	Kind        string `json:"kind"`
	Before      string `json:"before,omitempty"`
	After       string `json:"after,omitempty"`
}

const (
	Required       = "required"
	Removed        = "removed"
	Retyped        = "type_changed"
	Enum           = "enum_changed"
	Renamed        = "renamed"
	PossibleRename = "possible_rename"
)

type noExternalLoader struct{}

func (noExternalLoader) Load(location string) (any, error) {
	return nil, fmt.Errorf("external schema resource is unsupported: %s", location)
}

func DecodeJSON(r io.Reader, target any) error {
	decoder := json.NewDecoder(r)
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("unexpected data after JSON value")
	}
	return nil
}

func Parse(ctx context.Context, data []byte) (*Document, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var raw map[string]any
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		if err := DecodeJSON(bytes.NewReader(data), &raw); err != nil {
			return nil, fmt.Errorf("parse OpenAPI JSON: %w", err)
		}
	} else {
		if err := yaml.Unmarshal(data, &raw); err != nil {
			return nil, fmt.Errorf("parse OpenAPI YAML: %w", err)
		}
		// Normalize YAML into the JSON data model used by the schema validator.
		encoded, err := json.Marshal(raw)
		if err != nil {
			return nil, fmt.Errorf("normalize OpenAPI: %w", err)
		}
		if err := DecodeJSON(bytes.NewReader(encoded), &raw); err != nil {
			return nil, err
		}
	}
	version, _ := raw["openapi"].(string)
	if !strings.HasPrefix(version, "3.1.") {
		return nil, fmt.Errorf("expected OpenAPI 3.1.x, got %q", version)
	}
	paths, ok := raw["paths"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("OpenAPI paths object is missing")
	}
	if len(paths) > maxOperations {
		return nil, fmt.Errorf("OpenAPI exceeds the limit of %d paths", maxOperations)
	}
	budget := parseBudget{ctx: ctx}
	doc := &Document{
		Operations: make(map[string]*Operation),
		raw:        raw, compiler: jsonschema.NewCompiler(), cache: make(map[string]*jsonschema.Schema),
	}
	doc.compiler.UseLoader(noExternalLoader{})
	doc.compiler.AssertFormat()
	if err := doc.compiler.AddResource(resource, raw); err != nil {
		return nil, fmt.Errorf("register JSON Schema resource: %w", err)
	}
	for _, route := range sortedKeys(paths) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(route, "/") {
			continue
		}
		pathPtr := "/paths/" + escape(route)
		pathItem, pointer, err := doc.resolve(paths[route], pathPtr, &budget)
		if err != nil {
			return nil, err
		}
		for _, method := range methods {
			item, ok := pathItem[method].(map[string]any)
			if !ok {
				continue
			}
			if err := budget.chargePath(len(route) + len(pointer)); err != nil {
				return nil, err
			}
			if len(doc.Operations) >= maxOperations {
				return nil, fmt.Errorf("OpenAPI exceeds the limit of %d operations", maxOperations)
			}
			key := strings.ToUpper(method) + " " + route
			op := &Operation{Key: key, Method: strings.ToUpper(method), Path: route}
			op.ID, _ = item["operationId"].(string)
			op.Summary, _ = item["summary"].(string)
			if item["requestBody"] != nil {
				if err := doc.populateBody(op, item["requestBody"], pointer+"/"+method+"/requestBody", &budget); err != nil {
					return nil, fmt.Errorf("%s: %w", key, err)
				}
			}
			doc.Operations[key] = op
		}
	}
	return doc, ctx.Err()
}

func (d *Document) populateBody(op *Operation, rawBody any, pointer string, budget *parseBudget) error {
	body, pointer, err := d.resolve(rawBody, pointer, budget)
	if err != nil {
		return err
	}
	content, _ := body["content"].(map[string]any)
	media, _ := content["application/json"].(map[string]any)
	_, op.hasJSONBody = content["application/json"]
	rawSchema, ok := media["schema"].(map[string]any)
	if !ok {
		return nil
	}
	op.Pointer = pointer + "/content/application~1json/schema"
	schema, schemaPointer, err := d.resolve(rawSchema, op.Pointer, budget)
	if err != nil {
		return err
	}
	op.Definition = schemaPointer
	// Track declared top-level fields only. A field may move between
	// branches of a composition without disappearing from the contract.
	for _, keyword := range []string{"allOf", "anyOf", "oneOf", "if", "dependentSchemas", "patternProperties", "not"} {
		if _, exists := schema[keyword]; exists {
			op.Pointer = ""
			return nil
		}
	}
	if len(rawSchema) > 1 && rawSchema["$ref"] != nil {
		op.Pointer = ""
		return nil
	}
	op.BodyExample, _ = media["example"].(map[string]any)
	if op.BodyExample == nil {
		op.BodyExample, _ = schema["example"].(map[string]any)
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok && schema["type"] != "object" {
		op.Pointer = ""
		return nil
	}
	rawRequired, _ := schema["required"].([]any)
	if len(properties) > maxFieldsPerSchema || len(rawRequired) > maxFieldsPerSchema {
		return fmt.Errorf("OpenAPI request schema exceeds the limit of %d field declarations", maxFieldsPerSchema)
	}
	budget.fields += len(properties) + len(rawRequired)
	if budget.fields > maxExpandedFields {
		return fmt.Errorf("OpenAPI exceeds the limit of %d expanded field declarations", maxExpandedFields)
	}
	required := make(map[string]bool, len(rawRequired))
	for _, value := range rawRequired {
		if name, ok := value.(string); ok {
			required[name] = true
		}
	}
	op.Fields = make(map[string]Field, len(properties))
	for _, key := range sortedKeys(properties) {
		if err := budget.chargePath(len(schemaPointer) + 2*len(key)); err != nil {
			return err
		}
		fieldPointer := schemaPointer + "/properties/" + escape(key)
		rawProperty, ok := properties[key].(map[string]any)
		if !ok { // JSON Schema also permits boolean subschemas.
			op.Fields[key] = Field{Required: required[key], Pointer: fieldPointer, Definition: fieldPointer}
			continue
		}
		property, definition, err := d.resolve(rawProperty, fieldPointer, budget)
		if err != nil {
			return err
		}
		if readOnly, _ := property["readOnly"].(bool); readOnly {
			continue
		}
		field := Field{
			Type: typeString(property["type"]), Required: required[key],
			Pointer: fieldPointer, Definition: definition,
			shape: property,
		}
		field.replacement, _ = rawProperty["x-docreview-replaced-by"].(string)
		field.Constraint, _ = property["enum"].([]any)
		field.Sample, field.HasSample = sample(property)
		if !field.HasSample {
			field.Sample, field.HasSample = op.BodyExample[key]
		}
		op.Fields[key] = field
	}
	return nil
}

func sample(property map[string]any) (any, bool) {
	if value, ok := property["example"]; ok {
		return value, true
	}
	if examples, ok := property["examples"].([]any); ok && len(examples) != 0 {
		return examples[0], true
	}
	if value, ok := property["default"]; ok {
		return value, true
	}
	if values, ok := property["enum"].([]any); ok && len(values) == 1 {
		return values[0], true
	}
	return nil, false
}

func (d *Document) resolve(raw any, pointer string, budget *parseBudget) (map[string]any, string, error) {
	seen := make(map[string]bool)
	for {
		if err := budget.ctx.Err(); err != nil {
			return nil, "", err
		}
		obj, ok := raw.(map[string]any)
		if !ok {
			return nil, "", fmt.Errorf("expected object at %s", pointer)
		}
		ref, _ := obj["$ref"].(string)
		if ref == "" {
			return obj, pointer, nil
		}
		if !strings.HasPrefix(ref, "#/") || seen[ref] || len(seen) >= 64 {
			return nil, "", fmt.Errorf("unsupported or cyclic schema reference %q", ref)
		}
		seen[ref] = true
		if err := budget.chargePath(len(ref)); err != nil {
			return nil, "", err
		}
		var err error
		pointer, err = url.PathUnescape(ref[1:])
		if err != nil {
			return nil, "", fmt.Errorf("invalid reference %q: %w", ref, err)
		}
		raw = d.raw
		for token := range strings.SplitSeq(strings.TrimPrefix(pointer, "/"), "/") {
			budget.referenceSteps++
			if budget.referenceSteps > maxReferenceSteps {
				return nil, "", fmt.Errorf("OpenAPI exceeds the limit of %d reference steps", maxReferenceSteps)
			}
			key := strings.NewReplacer("~1", "/", "~0", "~").Replace(token)
			node, _ := raw.(map[string]any)
			raw = node[key]
		}
	}
}

func (d *Document) Validator(pointer string) (*jsonschema.Schema, error) {
	if compiled := d.cache[pointer]; compiled != nil {
		return compiled, nil
	}
	location := resource + (&url.URL{Fragment: pointer}).String()
	compiled, err := d.compiler.Compile(location)
	if err != nil {
		return nil, fmt.Errorf("compile schema %s: %w", pointer, err)
	}
	d.cache[pointer] = compiled
	return compiled, nil
}

// UnverifiedRetirements identifies lost coverage and existing opaque JSON
// bodies whose referenced definitions may have changed in the same document.
func UnverifiedRetirements(base, head *Document) []string {
	var operations []string
	changedDocument := false
	checkedDocument := false
	for key, previous := range base.Operations {
		current := head.Operations[key]
		if previous.Pointer != "" && (current == nil || current.Pointer == "") {
			operations = append(operations, key)
			continue
		}
		if previous.hasJSONBody && previous.Pointer == "" {
			if !checkedDocument {
				changedDocument = !reflect.DeepEqual(base.raw, head.raw)
				checkedDocument = true
			}
			if changedDocument {
				operations = append(operations, key)
			}
		}
	}
	slices.Sort(operations)
	return operations
}

func Compare(ctx context.Context, base, head *Document) (map[string][]Change, error) {
	changes := make(map[string][]Change)
	for key, current := range head.Operations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		prior := base.Operations[key]
		if prior == nil || prior.Pointer == "" || current.Pointer == "" {
			continue
		}
		var operationChanges []Change
		add := func(field, kind, pointer, before, after string) {
			operationChanges = append(operationChanges, Change{
				Operation: key, Pointer: pointer, Field: field, Kind: kind, Before: before, After: after,
			})
		}
		priorSpellings, currentSpellings := fieldSpellings(prior.Fields), fieldSpellings(current.Fields)
		// Process removals and renames first so a moved value can satisfy a
		// new required field without needing a separate example value.
		for _, name := range sortedKeys(prior.Fields) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if _, exists := current.Fields[name]; exists {
				continue
			}
			oldField := prior.Fields[name]
			if replacement := oldField.replacement; replacement != "" {
				newField, present := current.Fields[replacement]
				previousAlias, coexisted := prior.Fields[replacement]
				if present && coexisted && sameAliasShape(oldField, previousAlias, newField) {
					operationChanges = append(operationChanges, Change{
						Operation: key, Pointer: newField.Definition, Field: name, Kind: Renamed, Replacement: replacement,
					})
				} else {
					add(name, PossibleRename, current.Definition, "", "")
				}
				continue
			}
			spelling := normalizedFieldName(name)
			alternatives := currentSpellings[spelling]
			if len(alternatives) == 0 {
				add(name, Removed, current.Definition, oldField.Type, "")
				continue
			}
			if len(alternatives) == 1 && len(priorSpellings[spelling]) == 1 {
				newName := alternatives[0]
				newField := current.Fields[newName]
				if oldField.Type != "" && oldField.Type == newField.Type &&
					reflect.DeepEqual(oldField.Constraint, newField.Constraint) {
					operationChanges = append(operationChanges, Change{
						Operation: key, Pointer: newField.Definition, Field: name, Kind: Renamed, Replacement: newName,
					})
					continue
				}
			}
			add(name, PossibleRename, current.Definition, "", "")
		}
		for _, name := range sortedKeys(current.Fields) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			after := current.Fields[name]
			before := prior.Fields[name]
			if after.Required && !before.Required {
				add(name, Required, current.Definition+"/required", "", after.Type)
			}
			if before.Type != "" && after.Type != "" && before.Type != after.Type {
				add(name, Retyped, after.Definition+"/type", before.Type, after.Type)
			}
			if len(after.Constraint) > 0 && !reflect.DeepEqual(before.Constraint, after.Constraint) {
				add(name, Enum, after.Definition+"/enum", "", "")
			}
		}
		if len(operationChanges) != 0 {
			changes[key] = operationChanges
		}
	}
	return changes, ctx.Err()
}

func sameAliasShape(old, before, after Field) bool {
	shape := func(field Field) map[string]any {
		clean := maps.Clone(field.shape)
		for _, annotation := range []string{"title", "description", "deprecated", "example", "examples", "x-docreview-replaced-by"} {
			delete(clean, annotation)
		}
		return clean
	}
	if old.Type == "" {
		return false
	}
	prior := shape(old)
	return reflect.DeepEqual(prior, shape(before)) && reflect.DeepEqual(prior, shape(after))
}

func fieldSpellings(fields map[string]Field) map[string][]string {
	out := make(map[string][]string)
	for name := range fields {
		if normalized := normalizedFieldName(name); normalized != "" {
			out[normalized] = append(out[normalized], name)
		}
	}
	return out
}

func normalizedFieldName(name string) string {
	name = strings.ReplaceAll(name, "_", "")
	return strings.ToLower(strings.ReplaceAll(name, "-", ""))
}

func typeString(raw any) string {
	switch value := raw.(type) {
	case string:
		return value
	case []any:
		types := make([]string, 0, len(value))
		for _, item := range value {
			if s, ok := item.(string); ok {
				types = append(types, s)
			}
		}
		slices.Sort(types)
		return strings.Join(types, "|")
	default:
		return ""
	}
}

func escape(s string) string {
	return strings.NewReplacer("~", "~0", "/", "~1").Replace(s)
}

func sortedKeys[T any](items map[string]T) []string {
	keys := make([]string, 0, len(items))
	for key := range items {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
