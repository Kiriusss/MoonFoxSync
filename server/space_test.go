package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"kirius.local/kiriusdrive/internal/objectfmt"
)

func spacePreview(t *testing.T, f timelineFixture) spacePlan {
	t.Helper()
	raw, _ := f.request("GET", f.path+"/history-space", f.writer, nil, 200)
	var p spacePlan
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestHistorySpaceReclaimsHiddenBodyAndKeepsMergeBase(t *testing.T) {
	f := timelineFixtureAt(t)
	big := strings.Repeat("history-data", 16384)
	a := f.add("", big, "published")
	b := f.add(a.id, "now", "published")
	z := f.add(a.id, "offline", "fork")
	f.del(a.id, b.id, 200)
	plan := spacePreview(t, f)
	if plan.Objects != 1 || plan.Bytes != int64(len(big)) || plan.MergeBase < 1 {
		t.Fatalf("unexpected preview %+v", plan)
	}
	endpoint := f.path + "/history-space"
	f.request("POST", endpoint, f.reader, fields{"planToken": plan.Token}, 403)
	f.request("POST", endpoint, f.writer, fields{"planToken": plan.Token}, 200)
	ref := objectfmt.Ref{Kind: "chunk", Digest: hash([]byte(big))}
	f.s.archiveUse.RLock()
	deferred, waitErr := f.s.collectLibraryObjects(context.Background())
	_, statErr := os.Stat(f.s.path(ref))
	f.s.archiveUse.RUnlock()
	if deferred != 0 || waitErr != nil || statErr != nil {
		t.Fatal("active download lost its bytes", deferred, waitErr, statErr)
	}
	if _, err := f.s.collectLibraryObjects(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(f.s.path(ref)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected physical removal", err)
	}
	// Even an unexpired old publish proof cannot authorize an absent chunk.
	entries, err := objectfmt.ReadDir(a.root, f.s.read)
	if err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
	f.s.publishedBodies.put(publishedProof{id: entries[0].Digest, expires: time.Now().Add(time.Hour)})
	if err = f.s.verifyPublishedFile(entries[0].Digest, f.s.readForAudit, func(objectfmt.Ref) error { return nil }); err == nil {
		t.Fatal("old cache accepted reclaimed bytes")
	}
	visible, _ := f.request("GET", f.path+"/content?path=data.txt&snapshotId="+b.id, f.reader, nil, 200)
	if string(visible) != "now" {
		t.Fatal("retained version changed")
	}
	raw, _ := f.request("POST", f.path+"/merge/plan", f.writer, fields{"branchSnapshotId": z.id}, 200)
	var merge mergePlan
	if err := json.Unmarshal(raw, &merge); err != nil || !merge.BaseHidden || merge.Base != a.id || len(merge.Conflicts) != 1 || merge.Conflicts[0].TextAllowed {
		t.Fatal(merge, err)
	}
	args := mergeInput{Main: b.id, Branch: z.id, Request: newID(), Choices: []mergeChoice{{Path: "data.txt", Choice: "branch"}}}
	out, _ := f.request("POST", f.path+"/merge/commit", f.writer, args, 200)
	merged := parse(t, out)["snapshotId"].(string)
	v, _ := f.request("GET", f.path+"/content?path=data.txt&snapshotId="+merged, f.reader, nil, 200)
	if string(v) != "offline" {
		t.Fatal("merged output mismatch")
	}
	if p := spacePreview(t, f); p.Objects != 0 {
		t.Fatal(p)
	}
}

func TestHistorySpaceProtectsOffersSharedAndPinned(t *testing.T) {
	f := timelineFixtureAt(t)
	big := strings.Repeat("Z", 200000)
	a := f.add("", big, "published")
	b := f.add(a.id, "later", "published")
	hold := f.path + "/holds/" + newID()
	f.request("PUT", hold, f.writer, fields{"snapshotId": a.id, "path": ""}, 200)
	f.del(a.id, b.id, 409)
	if p := spacePreview(t, f); p.Objects != 0 {
		t.Fatalf("held snapshot reported reclaimable %+v", p)
	}
	f.request("DELETE", hold, f.writer, nil, 204)
	f.del(a.id, b.id, 200)
	first := spacePreview(t, f)
	if first.Objects != 1 {
		t.Fatal(first)
	}
	// A new pending session in this unit claims the bytes after preview.
	var d draft
	var previous []byte
	if err := f.s.db.QueryRow("SELECT draft FROM uploads WHERE snapshot=?", a.id).Scan(&previous); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(previous, &d); err != nil {
		t.Fatal(err)
	}
	d.RequestID, d.ID = newID(), newID()
	raw, _ := f.request("POST", f.path+"/uploads", f.writer, d, 201)
	session := "/uploads/" + parse(t, raw)["uploadId"].(string)
	ref := objectfmt.Ref{Kind: "chunk", Digest: hash([]byte(big))}
	f.request("POST", session+"/missing", f.writer, fields{"objects": []fields{{"kind": ref.Kind, "digest": ref.Digest, "size": len(big)}}}, 200)
	f.request("POST", f.path+"/history-space", f.writer, fields{"planToken": first.Token}, 409)
	if p := spacePreview(t, f); p.InFlight != 1 || p.Objects != 0 {
		t.Fatal(p)
	}
	// A simultaneous library on the same NAS uses the identical body.
	other := f
	var err error
	other.unit, err = f.s.AddUnit("shared")
	if err != nil {
		t.Fatal(err)
	}
	other.path = "/units/" + other.unit
	other.writer, _ = f.enroll(f.s, other.unit, "sync")
	other.add("", big, "published")
	if p := spacePreview(t, f); p.Shared < 1 || p.Objects != 0 {
		t.Fatal(p)
	}
	if data, err := f.s.read(ref); err != nil || string(data) != big {
		t.Fatal("shared data lost", err)
	}
}

// A process can exit after unlink and before committing its queue row. A fresh
// store must finish that operation idempotently and keep the visible version.
func TestHistorySpaceCrashAfterUnlink(t *testing.T) {
	f := timelineFixtureAt(t)
	big := strings.Repeat("G", 150000)
	a := f.add("", big, "published")
	head := f.add(a.id, "kept", "published")
	f.del(a.id, head.id, 200)
	plan := spacePreview(t, f)
	f.request("POST", f.path+"/history-space", f.writer, fields{"planToken": plan.Token}, 200)
	ref := objectfmt.Ref{Kind: "chunk", Digest: hash([]byte(big))}
	if err := os.Remove(f.s.path(ref)); err != nil {
		t.Fatal(err)
	}
	reopened, err := openStore(f.storeDir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err = reopened.collectLibraryObjects(t.Context()); err != nil {
		t.Fatal(err)
	}
	var queued int
	if err = reopened.db.QueryRow("SELECT COUNT(*) FROM removed_library_objects WHERE kind=? AND digest=?", ref.Kind, ref.Digest).Scan(&queued); err != nil || queued != 0 {
		t.Fatal(queued, err)
	}
	body, _ := f.request("GET", f.path+"/content?path=data.txt&snapshotId="+head.id, f.reader, nil, 200)
	if string(body) != "kept" {
		t.Fatal("lost visible data")
	}
}
