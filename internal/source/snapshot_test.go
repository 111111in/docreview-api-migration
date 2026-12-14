package source

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDirectoryScanBudgets(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "one.md"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := OpenDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	snapshot.budget.bytes.Store(maxScanBytes - 3)
	if _, err := snapshot.Read("one.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Read("one.md"); !errors.Is(err, errScanBudget) {
		t.Fatalf("aggregate byte budget: %v", err)
	}
	snapshot.budget.bytes.Store(0)
	snapshot.budget.files.Store(maxSourceFiles)
	if _, err := snapshot.Read("one.md"); !errors.Is(err, errScanBudget) {
		t.Fatalf("file count budget: %v", err)
	}
}
