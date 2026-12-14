package migration

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceLoadsScopedIdentities(t *testing.T) {
	pull, config := postgresFixture(1)
	registry := Registry{pull.Repository: config}
	path := filepath.Join(t.TempDir(), "access.json")
	token := strings.Repeat("a", 64)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	entry := fmt.Sprintf(`{"name":"alice","role":"reviewer","token_sha256":%q,"providers":["EXAMPLE/API"]}`, hash)
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(`{"users":[`+data+`]}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(entry)
	access, err := LoadAccess(path, registry)
	if err != nil || !access.SharesToken(token) ||
		!access.entries[0].permits(pull.Repository) || access.entries[0].permits("example/other") {
		t.Fatalf("valid access file was parsed incorrectly: %v", err)
	}
	for _, bad := range []string{
		entry + "," + strings.Replace(entry, "alice", "bob", 1),
		strings.Replace(entry, "EXAMPLE/API", "example/other", 1),
		strings.Replace(entry, "reviewer", "unknown", 1),
	} {
		write(bad)
		if _, err := LoadAccess(path, registry); err == nil {
			t.Fatal("invalid access file was accepted")
		}
	}
}
