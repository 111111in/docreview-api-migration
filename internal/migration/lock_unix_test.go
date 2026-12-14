//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package migration

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUnixStateDirectoryRestrictsOnlyEmptyOwnedDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0700 {
		t.Fatalf("state directory permissions = %o", info.Mode().Perm())
	}

	shared := filepath.Join(t.TempDir(), "existing")
	if err := os.Mkdir(shared, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "existing-state"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0755); err != nil {
		t.Fatal(err)
	}
	if store, err := OpenStore(shared); err == nil {
		store.Close()
		t.Fatal("expected an existing non-private directory to be refused")
	}
}
