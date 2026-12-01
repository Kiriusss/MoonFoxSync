package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRestoreNamePreflightUsesDestinationSemantics(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "Mixed"), []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	_, statErr := os.Stat(filepath.Join(root, "mixed"))
	err := checkRestoreNameGroups(t.Context(), root, "docs", map[string][]string{"draft.md": {"Draft.md", "draft.md"}})
	if statErr == nil {
		if err == nil || !strings.Contains(err.Error(), "docs/Draft.md") || !strings.Contains(err.Error(), "docs/draft.md") {
			t.Fatal("missing names", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	files, e := os.ReadDir(root)
	if e != nil || len(files) != 1 {
		t.Fatal(files, e)
	}
}
