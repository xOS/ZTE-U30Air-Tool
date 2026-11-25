package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMigrateStateDir(t *testing.T) {
	root := t.TempDir()
	previous, current := filepath.Join(root, "old"), filepath.Join(root, "new")
	if err := os.MkdirAll(filepath.Join(previous, "openlist"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(previous, "openlist", "config"), []byte("existing settings"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(current, 0700); err != nil {
		t.Fatal(err)
	}
	if err := migrateStateDir(current, previous); err == nil {
		t.Fatal("directory collision should stop migration")
	}
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migrateStateDir(current, previous); err != nil {
			t.Fatal(err)
		}
	}
	result := filepath.Join(current, "openlist", "config")
	data, err := os.ReadFile(result)
	if err != nil || string(data) != "existing settings" {
		t.Fatalf("moved data = %q, %v", data, err)
	}
	if _, err := os.Lstat(previous); !os.IsNotExist(err) {
		t.Fatalf("old directory still exists: %v", err)
	}
}

func TestMigrateStateDirRejectsMultipleSources(t *testing.T) {
	root := t.TempDir()
	current, previous, legacy := filepath.Join(root, "current"), filepath.Join(root, "previous"), filepath.Join(root, "legacy")
	for _, path := range []string{previous, legacy} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrateStateDir(current, previous, legacy); err == nil {
		t.Fatal("multiple sources should stop migration")
	}
	for _, path := range []string{previous, legacy} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("migration changed %s: %v", path, err)
		}
	}
	if _, err := os.Stat(current); !os.IsNotExist(err) {
		t.Fatalf("new directory was created: %v", err)
	}
}
