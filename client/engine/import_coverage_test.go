package engine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMixedFolderImportCoversLooseFiles(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	dir := t.TempDir()
	inputs := []string{"index.txt", "lab/summary.txt", "lab/notes/report.md", "lab/model/go.mod", "photos/photo.txt"}
	for _, name := range inputs {
		makeFile(t, dir, name, name)
	}
	discovery, err := DiscoverProjects(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	sources := append(discovery.Items, discovery.Remainder...)
	for _, name := range inputs {
		covered := 0
		path := filepath.Join(dir, filepath.FromSlash(name))
		for _, s := range sources {
			if inside(s.Path, path) {
				covered++
			}
		}
		if covered != 1 {
			t.Fatalf("%s has %d sources: %+v", name, covered, sources)
		}
	}
	remote, err := f.s.Remote(ctx)
	if err != nil {
		t.Fatal(err)
	}
	project, err := remote.NewProject(ctx, f.unit, "0a5243d3-d4c2-4916-99e6-f2a6c7410099", "index", "")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "index.txt")
	b, err := f.s.ImportProject(ctx, "", project.UnitID, file, "", nil)
	if err != nil || b.Profile != "file" {
		t.Fatal(b, err)
	}
	point, err := f.s.Snapshot(ctx, b.Unit, "first")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Sync(ctx, b.Unit, point.ID); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "restored.txt")
	if _, err := remote.Restore(ctx, b.Unit, point.ID, "index.txt", dest); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(dest, "index.txt"))
	if err != nil || string(content) != "index.txt" {
		t.Fatal(string(content), err)
	}
}
