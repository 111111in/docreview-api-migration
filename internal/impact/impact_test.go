package impact

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrustHostAndExclusiveBodyBeforeEditing(t *testing.T) {
	config, err := Load(filepath.Join("..", "..", "examples", "impact", "impact.json"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	const client = `package caller
import (
	"bytes"
	"encoding/json"
	request "net/http"
)
func ambiguous(events []string) {
	body, _ := json.Marshal(map[string]any{"event_types": events})
	_, _ = request.NewRequest("POST", "https://api.example.test/api/v1/app/demo/msg/search", bytes.NewReader(body))
	_, _ = request.NewRequest("POST", "https://api.example.test/api/v1/app/demo/exports", bytes.NewReader(body))
}
func unrelatedHost(events []string) {
	body, _ := json.Marshal(map[string]any{"event_types": events})
	_, _ = request.NewRequest("POST", "https://other.example.test/api/v1/app/demo/msg/search", bytes.NewReader(body))
}
func proven(events []string) {
	body, _ := json.Marshal(map[string]any{"event_types": events})
	_, _ = request.NewRequest("POST", "https://api.example.test/api/v1/app/demo/msg/search", bytes.NewReader(body))
}
func conflict(events []string) {
	body, _ := json.Marshal(map[string]any{"event_types": events, "eventTypes": []string{}})
	_, _ = request.NewRequest("POST", "https://api.example.test/api/v1/app/demo/msg/search", bytes.NewReader(body))
}
`
	if err := os.WriteFile(filepath.Join(root, "client.go"), []byte(client), 0644); err != nil {
		t.Fatal(err)
	}
	config.Provider.Docs = nil
	config.Consumers = []Consumer{{Name: "probe", Repo: root, Roots: []string{"."}, Hosts: []string{"api.example.test"}}}
	report, err := Run(t.Context(), *config)
	if err != nil {
		t.Fatal(err)
	}
	c := report.Consumers[0]
	if c.Requests != 4 || len(c.Findings) != 3 ||
		c.Findings[0].Status != Manual || c.Findings[1].Status != PatchReady || c.Findings[2].Status != Manual ||
		len(c.Warnings) != 0 {
		t.Fatalf("unexpected request evidence: %+v", c)
	}
	if strings.Count(c.Patch, "\n+\tbody, _ := json.Marshal(map[string]any{\"eventTypes\": events})\n") != 1 {
		t.Fatalf("expected just one key edit:\n%s", c.Patch)
	}
}

func TestNamedRequestEditsOnlyDedicatedType(t *testing.T) {
	config, err := Load(filepath.Join("..", "..", "examples", "impact", "impact.json"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	const client = `package caller
import (
	"bytes"
	"encoding/json"
	"net/http"
)
func dedicated(events []string) {
	request := onlySearch{Events: events}
	body, _ := json.Marshal(request)
	_, _ = http.NewRequest("POST", "https://api.example.test/api/v1/app/demo/msg/search", bytes.NewReader(body))
}
func shared(events []string) {
	body, _ := json.Marshal(sharedRequest{Events: events})
	_, _ = http.NewRequest("POST", "https://api.example.test/api/v1/app/demo/msg/search", bytes.NewReader(body))
}
func export(events []string) {
	body, _ := json.Marshal(sharedRequest{Events: events})
	_, _ = http.NewRequest("POST", "https://api.example.test/api/v1/app/demo/exports", bytes.NewReader(body))
}
func variant(events []string) {
	body, _ := json.Marshal(otherBuildRequest{Events: events})
	_, _ = http.NewRequest("POST", "https://api.example.test/api/v1/app/demo/msg/search", bytes.NewReader(body))
}
func tested(events []string) {
	body, _ := json.Marshal(testRequest{Events: events})
	_, _ = http.NewRequest("POST", "https://api.example.test/api/v1/app/demo/msg/search", bytes.NewReader(body))
}
`
	tag := "\x60json:\"event_types,omitempty\" db:\"event_types\"\x60"
	models := "package caller\n\n" +
		"type onlySearch struct { Events []string " + tag + " }\n" +
		"type sharedRequest struct { Events []string " + tag + " }\n" +
		"type otherBuildRequest struct { Events []string " + tag + " }\n" +
		"type testRequest struct { Events []string " + tag + " }\n"
	for name, contents := range map[string]string{
		"client.go": client, "requests.go": models,
		"variant.go":     "//go:build docreview_extra_test_variant\n\npackage caller\n\nvar elsewhere = otherBuildRequest{}\n",
		"client_test.go": "package caller\n\nvar exercised = testRequest{}\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0644); err != nil {
			t.Fatal(err)
		}
	}

	config.Provider.Docs = nil
	config.Consumers = []Consumer{
		{Name: "full", Repo: root, Roots: []string{"."}, Hosts: []string{"api.example.test"}},
		{Name: "partial", Repo: root, Roots: []string{"client.go", "requests.go"}, Hosts: []string{"api.example.test"}},
	}
	report, err := Run(t.Context(), *config)
	if err != nil {
		t.Fatal(err)
	}
	full, partial := report.Consumers[0], report.Consumers[1]
	if full.Requests != 5 || len(full.Findings) != 4 ||
		full.Findings[0].Status != PatchReady || full.Findings[1].Status != Manual ||
		full.Findings[2].Status != Manual || full.Findings[3].Status != Manual {
		t.Fatalf("unexpected named request results: %+v", full.Findings)
	}
	want := "\n+type onlySearch struct { Events []string \x60json:\"eventTypes,omitempty\" db:\"event_types\"\x60 }\n"
	if !strings.Contains(full.Patch, "+++ b/requests.go\n") ||
		!strings.Contains(full.Patch, want) || strings.Contains(full.Patch, "+++ b/client.go\n") ||
		strings.Count(full.Patch, "\n+") != 2 {
		t.Fatalf("expected only the dedicated declaration tag to change:\n%s", full.Patch)
	}
	if len(partial.Findings) != 4 || partial.Findings[0].Status != Manual || partial.Patch != "" {
		t.Fatalf("partial package scan should not edit a declaration: %+v", partial)
	}
}
