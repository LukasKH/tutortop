package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

// copyAndSwapDir is the cross-filesystem fallback when os.Rename fails.
func TestCopyAndSwapDir(t *testing.T) {
	src := filepath.Join(t.TempDir(), "legacy")
	if err := os.MkdirAll(filepath.Join(src, "tasks", "0001-sum", "hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := "package task\n"
	if err := os.WriteFile(filepath.Join(src, "tasks", "0001-sum", "hidden", "sum_hidden_test.go"), []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}

	wsDir := t.TempDir()
	dst := filepath.Join(wsDir, ".tutortop", "private")
	stageParent := filepath.Join(wsDir, ".tutortop", "chat")
	if err := copyAndSwapDir(src, dst, stageParent); err != nil {
		t.Fatalf("copyAndSwapDir() error = %v", err)
	}

	got, err := os.ReadFile(filepath.Join(dst, "tasks", "0001-sum", "hidden", "sum_hidden_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("copied file = %q, want %q", got, want)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("src still exists after swap: %v", err)
	}
	if entries, _ := os.ReadDir(stageParent); len(entries) != 0 {
		t.Errorf("staging dir left behind entries: %v", entries)
	}
}
