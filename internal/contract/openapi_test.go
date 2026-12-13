package contract

import (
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
			base, err := Parse([]byte(tc.base))
			if err != nil {
				t.Fatal(err)
			}
			head, err := Parse([]byte(tc.head))
			if err != nil {
				t.Fatal(err)
			}
			changes := Compare(base, head)["POST /api/v1/app/{app_id}/msg/search"]
			if !slices.ContainsFunc(changes, func(change Change) bool {
				return change.Field == "event_types" && change.Kind == tc.kind &&
					(tc.kind != Renamed || change.Replacement == "eventTypes")
			}) {
				t.Fatalf("expected event_types change %q, got %+v", tc.kind, changes)
			}
		})
	}
}
