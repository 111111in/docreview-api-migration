package contract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRetiringCoexistingFieldsRequiresExplicitCompatibleAlias(t *testing.T) {
	fixture := func(parts ...string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(append([]string{"..", "..", "examples"}, parts...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	compatible := fixture("migration", "openapi-compatible.yaml")
	retired := fixture("impact", "provider", "head", "openapi.yaml")
	for _, tc := range []struct {
		name, base, head, kind string
	}{
		{"compatible alias", compatible, retired, Renamed},
		{"undeclared alias", strings.ReplaceAll(compatible, "                  x-docreview-replaced-by: eventTypes\n", ""), retired, PossibleRename},
		{"different array item type", compatible, strings.Replace(retired, "items: {type: string}", "items: {type: integer}", 1), PossibleRename},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := Parse(t.Context(), []byte(tc.base))
			if err != nil {
				t.Fatal(err)
			}
			head, err := Parse(t.Context(), []byte(tc.head))
			if err != nil {
				t.Fatal(err)
			}
			diff, err := Compare(t.Context(), base, head)
			if err != nil {
				t.Fatal(err)
			}
			changes := diff["POST /api/v1/app/{app_id}/msg/search"]
			if !slices.ContainsFunc(changes, func(change Change) bool {
				return change.Field == "event_types" && change.Kind == tc.kind &&
					(tc.kind != Renamed || change.Replacement == "eventTypes")
			}) {
				t.Fatalf("expected event_types change %q, got %+v", tc.kind, changes)
			}
		})
	}
}

func TestOpenAPIBudgetCountsFieldsAcrossOperations(t *testing.T) {
	fields := make(map[string]any)
	for i := range 1024 {
		fields[fmt.Sprintf("field%d", i)] = true
	}
	paths := make(map[string]any)
	for i := range maxExpandedFields/len(fields) + 1 {
		paths[fmt.Sprintf("/route%d", i)] = map[string]any{"post": map[string]any{"requestBody": map[string]any{"$ref": "#/body"}}}
	}
	body := map[string]any{"content": map[string]any{"application/json": map[string]any{
		"schema": map[string]any{"type": "object", "properties": fields},
	}}}
	spec, err := json.Marshal(map[string]any{"openapi": "3.1.0", "paths": paths, "body": body})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "expanded field declarations") {
		t.Fatalf("expected shared field limit, got %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Parse(ctx, spec); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected parsing cancellation, got %v", err)
	}
	if _, err := Compare(ctx, &Document{}, &Document{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected comparison cancellation, got %v", err)
	}
}

func TestExistingOpaqueRequestRequiresReviewWhenContractChanges(t *testing.T) {
	const fixture = `{"openapi":"3.1.0","paths":{"/events":{"post":{"requestBody":{"content":{"application/json":{"schema":{"anyOf":[{"type":"object","properties":{"title":{"type":"string"}}}]}}}}}}}}`
	base, err := Parse(t.Context(), []byte(fixture))
	if err != nil {
		t.Fatal(err)
	}
	if unknown := UnverifiedRetirements(base, base); len(unknown) != 0 {
		t.Fatalf("unchanged contract should not require another review: %v", unknown)
	}
	head, err := Parse(t.Context(), []byte(strings.Replace(fixture, `"title"`, `"label"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if unknown := UnverifiedRetirements(base, head); !slices.Equal(unknown, []string{"POST /events"}) {
		t.Fatalf("expected existing opaque operation to be blocked: %v", unknown)
	}
}
