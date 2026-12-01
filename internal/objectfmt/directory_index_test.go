package objectfmt

import (
	"fmt"
	"slices"
	"testing"
)

func TestDirectoryIndexNameAndFolderPages(t *testing.T) {
	objects := map[Ref][]byte{}
	store := func(ref Ref, b []byte) error { objects[ref] = slices.Clone(b); return nil }
	const members = 18000 // crosses the in-memory leaf budget
	entries := make([]Entry, members)
	for i := range entries {
		kind := "file"
		if i%5 == 0 {
			kind = "directory"
		}
		entries[i] = Entry{Name: fmt.Sprintf("member-%05d", i), Kind: kind, Digest: Digest(nil)}
	}
	root, err := BuildDir(entries, store)
	if err != nil {
		t.Fatal(err)
	}
	loads := 0
	load := func(ref Ref) ([]byte, error) { loads++; return objects[ref], nil }
	idx, err := IndexDirectory(root, load)
	if err != nil || idx.Len() != members {
		t.Fatal(idx, err)
	}
	ordered := slices.Clone(entries)
	slices.SortStableFunc(ordered, func(a, b Entry) int {
		if (a.Kind == "directory") == (b.Kind == "directory") {
			return 0
		}
		if a.Kind == "directory" {
			return -1
		}
		return 1
	})
	for _, start := range []int{0, 255, 3570, 9214, 15513, 17995, 18000} {
		for _, folders := range []bool{false, true} {
			want := entries
			if folders {
				want = ordered
			}
			loads = 0
			page, err := idx.Page(start, 70, folders, load)
			if err != nil || !slices.Equal(page, want[start:min(members, start+70)]) || loads > 4 {
				t.Fatalf("page %d folders %t loads %d error %v", start, folders, loads, err)
			}
		}
	}
	loads = 0
	entry, ok, err := idx.Lookup(entries[members-1].Name, load)
	if err != nil || !ok || entry != entries[members-1] || loads > 1 {
		t.Fatal(entry, ok, err, loads)
	}
	if _, found, err := idx.Lookup("missing", load); found || err != nil {
		t.Fatal(found, err)
	}
}
