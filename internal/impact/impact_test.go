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
