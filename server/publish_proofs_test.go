package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kirius.local/kiriusdrive/internal/objectfmt"
)

func TestPublishProofAcrossSmallEdits(t *testing.T) {
	f := timelineFixtureAt(t)
	if _, ok := proofDevice(filepath.Join(f.storeDir, "objects")); !ok {
		t.Skip("this temporary volume does not support local proof reuse")
	}
	large := bytes.Repeat([]byte("unchanged file\n"), 128<<10)
	chunk := objectfmt.Ref{Kind: "chunk", Digest: hash(large)}
	// Give the stored chunk a settled ctime before the first full publish.
	// The uploader must still negotiate, upload and authorize its first use.
	if err := f.s.install(chunk, large); err != nil {
		t.Fatal(err)
	}
	disk := f.s.path(chunk)
	st, ok := proofStamp(disk, nil)
	if !ok || st.ctimeNS == 0 {
		t.Skip("this temporary volume has no subsecond ctime")
	}
	if delay := time.Until(time.Unix(st.ctimeSec+1, 0)); delay > 0 {
		time.Sleep(delay + time.Millisecond)
	}
	var largeFile string
	publish := func(parent, note string) testPoint {
		return f.addDraft(parent, note, "published", func(d *draft, save objectfmt.Store) {
			var err error
			largeFile, err = objectfmt.BuildFile(bytes.NewReader(large), save)
			if err != nil {
				t.Fatal(err)
			}
			small, err := objectfmt.BuildFile(strings.NewReader(note), save)
			if err != nil {
				t.Fatal(err)
			}
			d.Root, err = objectfmt.BuildDir([]objectfmt.Entry{{Name: "unchanged", Kind: "file", Digest: largeFile}, {Name: "notes", Kind: "file", Digest: small}}, save)
			if err != nil {
				t.Fatal(err)
			}
			d.Attachments = []asset{}
		})
	}
	a := publish("", "alpha")
	if _, ok := f.s.publishedBodies.get(largeFile, time.Now()); !ok {
		t.Fatal("baseline not verified")
	}
	b := publish(a.id, "beta")
	c := publish(b.id, "gamma")
	if got := f.s.publishedBodies.reused.Load(); got != 2 {
		t.Fatalf("two small edits reused %d complete files, want 2", got)
	}
	// Reuse adds every chunk to each new snapshot's reachable ref closure.
	for _, point := range []testPoint{b, c} {
		var found bool
		if err := f.s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM refs WHERE unit=? AND snapshot=? AND kind=? AND digest=?)", f.unit, point.id, chunk.Kind, chunk.Digest).Scan(&found); err != nil || !found {
			t.Fatalf("reachable chunk omitted: %v", err)
		}
	}

	// A separate unit can offer the same manifest and tree but cannot use the
	// warmed file proof to acquire a chunk it has never been granted.
	other, err := f.s.AddUnit("separate unit")
	if err != nil {
		t.Fatal(err)
	}
	writer, _ := f.enroll(f.s, other, "sync")
	var objects, items []fields
	collect := func(ref objectfmt.Ref, b []byte) error {
		if ref.Kind != "chunk" {
			objects = append(objects, fields{"kind": ref.Kind, "digest": ref.Digest, "size": len(b)})
			items = append(items, fields{"kind": ref.Kind, "digest": ref.Digest, "data": bytes.Clone(b)})
		}
		return nil
	}
	id, err := objectfmt.BuildFile(bytes.NewReader(large), collect)
	if err != nil {
		t.Fatal(err)
	}
	root, err := objectfmt.BuildDir([]objectfmt.Entry{{Name: "private", Kind: "file", Digest: id}}, collect)
	if err != nil {
		t.Fatal(err)
	}
	d := draft{RequestID: newID(), ID: newID(), Root: root, Captured: stamp(time.Now()), Revision: 1, Links: []json.RawMessage{}, Attachments: []asset{}}
	reply, _ := f.request("POST", "/units/"+other+"/uploads", writer, d, 201)
	session := "/uploads/" + parse(t, reply)["uploadId"].(string)
	f.request("POST", session+"/missing", writer, fields{"objects": objects}, 200)
	f.request("POST", session+"/batch", writer, fields{"items": items}, 200)
	fail, _ := f.request("POST", session+"/finalize", writer, nil, 409)
	var defect problem
	if err := json.Unmarshal(fail, &defect); err != nil || defect.Code != "OBJECTS_MISSING" || len(defect.Missing) != 1 || defect.Missing[0] != chunk {
		t.Fatalf("unauthorized chunk: %s", fail)
	}

	// Damage reported by another read must force a full content check even
	// when every stamp still matches a previously successful publication.
	f.s.damagedObjects.Store(chunk, true)
	if err := f.s.verifyPublishedFile(largeFile, f.s.readForAudit, func(objectfmt.Ref) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := f.s.publishedBodies.reused.Load(); got != 2 {
		t.Fatalf("damaged marker treated as a proof hit: %d", got)
	}
	f.s.damagedObjects.Delete(chunk)
	f.request("PUT", f.path+"/holds/"+newID(), f.writer, fields{"snapshotId": c.id, "path": "unchanged"}, 200)
	if got := f.s.publishedBodies.reused.Load(); got != 2 {
		t.Fatalf("hold used publish cache: %d", got)
	}

	before, err := os.Stat(disk)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Clone(large)
	corrupt[0] ^= 1
	if err = os.WriteFile(disk, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(disk, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := f.s.db.QueryRow("SELECT root FROM snapshots WHERE unit=? AND id=?", f.unit, c.id).Scan(&d.Root); err != nil {
		t.Fatal(err)
	}
	d.ID, d.RequestID, d.Base, d.Parent = newID(), newID(), &c.id, &c.id
	reply, _ = f.request("POST", f.path+"/uploads", f.writer, d, 201)
	session = "/uploads/" + parse(t, reply)["uploadId"].(string)
	fail, _ = f.request("POST", session+"/finalize", f.writer, nil, 409)
	if err := json.Unmarshal(fail, &defect); err != nil || defect.Code != "OBJECTS_MISSING" || len(defect.Missing) != 1 || defect.Missing[0] != chunk {
		t.Fatalf("tampered chunk: %s", fail)
	}
	f.request("GET", f.path+"/snapshots/"+d.ID, f.reader, nil, 404)
	f.request("PUT", f.path+"/holds/"+newID(), f.writer, fields{"snapshotId": c.id, "path": "unchanged"}, 409)
	if got := f.s.publishedBodies.reused.Load(); got != 2 {
		t.Fatalf("untrusted file treated as proof hit: %d", got)
	}
}

func TestPublishedProofExpirationAndBound(t *testing.T) {
	var p publishedProofs
	now := time.Now()
	p.put(publishedProof{id: "expired", expires: now})
	if _, ok := p.get("expired", now); ok {
		t.Fatal("expired proof reused")
	}
	for i := 0; i <= maxPublishedProofs; i++ {
		p.put(publishedProof{id: fmt.Sprint(i), expires: now.Add(time.Hour)})
	}
	if _, ok := p.get("0", now); ok || len(p.byFile) != maxPublishedProofs {
		t.Fatal("proof capacity not bounded")
	}
}
