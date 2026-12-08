package workspace_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LukasKH/tutortop/internal/workspace"
)

// A workspace saved by a newer Tutortop, for example on another computer that
// syncs with this one, isn't opened: this build might misread its files. It
// still shows on Home, saying why, and can be deleted.
func TestOpenRefusesNewerFormat(t *testing.T) {
	store := &workspace.Store{Root: t.TempDir()}
	w, err := store.Create("Learn Go", "claude")
	if err != nil {
		t.Fatal(err)
	}
	setVersion(t, w, workspace.FormatVersion+1)

	if _, err := store.Open(w.ID); err == nil || !strings.Contains(err.Error(), "newer version of Tutortop") {
		t.Fatalf("Open = %v, want a refusal that asks to update Tutortop", err)
	}
	list, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Problem == "" {
		t.Errorf("List = %+v, want the workspace with its problem", list)
	}
	if err := store.Delete(w.ID); err != nil {
		t.Errorf("Delete = %v", err)
	}
}

// Workspaces from before the version was kept are version 1, and saving one
// records it.
func TestWorkspaceWithoutVersionIsVersionOne(t *testing.T) {
	store := &workspace.Store{Root: t.TempDir()}
	w, err := store.Create("Learn Go", "claude")
	if err != nil {
		t.Fatal(err)
	}
	setVersion(t, w, 0)
	w, err = store.Open(w.ID)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	if err := w.SetIcon("go"); err != nil {
		t.Fatal(err)
	}
	if got := readVersion(t, w); got != workspace.FormatVersion {
		t.Errorf("version after saving = %d, want %d", got, workspace.FormatVersion)
	}
}

// setVersion rewrites the format version in w's workspace.json; 0 removes it.
func setVersion(t *testing.T, w *workspace.Workspace, v int) {
	t.Helper()
	p := filepath.Join(w.Dir, ".tutortop", "workspace.json")
	meta := readMeta(t, p)
	if v == 0 {
		delete(meta, "version")
	} else {
		meta["version"] = v
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readVersion(t *testing.T, w *workspace.Workspace) int {
	t.Helper()
	v, _ := readMeta(t, filepath.Join(w.Dir, ".tutortop", "workspace.json"))["version"].(float64)
	return int(v)
}

func readMeta(t *testing.T, p string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal(b, &meta); err != nil {
		t.Fatal(err)
	}
	return meta
}
