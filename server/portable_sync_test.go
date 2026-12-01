package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"testing"

	"kirius.local/kiriusdrive/internal/objectfmt"
	"kirius.local/kiriusdrive/internal/portable"
)

// Exercise actual uploads, merge, per-file reads and portable ZIP downloads.
func TestPortableMergeAndArchive(t *testing.T) {
	f := timelineFixtureAt(t)
	point := func(parent, want string, files map[string]string) testPoint {
		return f.addDraft(parent, "", want, func(d *draft, save objectfmt.Store) {
			var entries []objectfmt.Entry
			for name, content := range files {
				id, err := objectfmt.BuildFile(strings.NewReader(content), save)
				if err != nil {
					t.Fatal(err)
				}
				entries = append(entries, objectfmt.Entry{Name: name, Kind: "file", Digest: id})
			}
			var err error
			d.Root, err = objectfmt.BuildDir(entries, save)
			if err != nil {
				t.Fatal(err)
			}
		})
	}
	base := point("", "published", map[string]string{".DS_Store": "before"})
	a := point(base.id, "published", map[string]string{"Draft.md": "one", ".DS_Store": "main"})
	b := point(base.id, "fork", map[string]string{"draft.md": "two", ".DS_Store": "fork"})
	body, _ := f.request("POST", f.path+"/merge/plan", f.writer, fields{"branchSnapshotId": b.id}, 200)
	var plan mergePlan
	if err := json.Unmarshal(body, &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Renames) != 1 || len(plan.Conflicts) != 0 || plan.Renames[0].From != "draft.md" || portable.Key(plan.Renames[0].To) == "draft.md" {
		t.Fatal(plan)
	}
	merged, _ := f.request("POST", f.path+"/merge/commit", f.writer, fields{"mainHead": a.id, "branchSnapshotId": b.id, "requestId": newID(), "choices": []mergeChoice{}}, 200)
	id := parse(t, merged)["snapshotId"].(string)
	for name, text := range map[string]string{"Draft.md": "one", plan.Renames[0].To: "two", ".DS_Store": "main"} {
		data, _ := f.request("GET", f.path+"/content?snapshotId="+id+"&path="+url.QueryEscape(name), f.reader, nil, 200)
		if string(data) != text {
			t.Fatal(name, string(data))
		}
	}
	existing := point(id, "published", map[string]string{"Photo.JPG": "first", "photo.jpg": "second", "Café.txt": "NFC", "Cafe\u0301.txt": "NFD"})
	data, _ := f.request("GET", f.path+"/archive?snapshotId="+existing.id, f.reader, nil, 200)
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	contents := map[string]string{}
	var mappings []portableRename
	for _, z := range archive.File {
		key := portable.Key(z.Name)
		if names[key] {
			t.Fatal("portable name collision", z.Name)
		}
		names[key] = true
		if z.FileInfo().IsDir() {
			continue
		}
		r, err := z.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		if z.Name == "MoonFoxSync-filenames.json" {
			if err = json.Unmarshal(raw, &mappings); err != nil {
				t.Fatal(err)
			}
		} else {
			contents[z.Name] = string(raw)
		}
	}
	if len(contents) != 4 || len(mappings) != 2 {
		t.Fatal(contents, mappings)
	}
	for _, m := range mappings {
		expected := map[string]string{"photo.jpg": "second", "Café.txt": "NFC"}[m.From]
		if expected == "" || contents[m.To] != expected {
			t.Fatal(m, contents)
		}
	}
}

func TestPolicyPreviewRejectsChangedProtectedSet(t *testing.T) {
	f := timelineFixtureAt(t)
	a := f.add("", "old", "published")
	b := f.add(a.id, "new", "published")
	hold := f.path + "/holds/" + newID()
	f.request("PUT", hold, f.writer, fields{"snapshotId": a.id, "path": "data.txt"}, 200)
	endpoint := f.path + "/history-policy"
	args := fields{"mode": "latest", "value": 1, "expectedHead": b.id}
	p, _ := f.request("POST", endpoint+"/preview", f.writer, args, 200)
	preview := parse(t, p)
	if preview["removeCount"] != float64(0) {
		t.Fatal(preview)
	}
	args["planToken"] = preview["planToken"]
	f.request("DELETE", hold, f.writer, nil, 204)
	f.request("PUT", endpoint, f.writer, args, 409)
	f.request("GET", f.path+"/snapshots/"+a.id, f.reader, nil, 200)
	delete(args, "planToken")
	p, _ = f.request("POST", endpoint+"/preview", f.writer, args, 200)
	preview = parse(t, p)
	if preview["removeCount"] != float64(1) {
		t.Fatal(preview)
	}
	args["planToken"] = preview["planToken"]
	f.request("PUT", endpoint, f.writer, args, 200)
	f.request("GET", f.path+"/snapshots/"+a.id, f.reader, nil, 404)
}
