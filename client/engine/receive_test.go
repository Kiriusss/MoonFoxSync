package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestReceivePreservesLocalWorkAndResumes(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	write := func(root, p, s string) {
		t.Helper()
		dst := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	requireFile := func(root, p, s string) {
		t.Helper()
		b, e := os.ReadFile(filepath.Join(root, p))
		if e != nil || string(b) != s {
			t.Fatal(p, string(b), e)
		}
	}
	write(f.source, "docs/a.md", "old")
	write(f.source, "remove.txt", "remove me")
	write(f.source, "local.txt", "start")
	save := func() Snapshot {
		t.Helper()
		v, e := f.s.Snapshot(ctx, f.unit, "")
		if e != nil {
			t.Fatal(e)
		}
		if _, e = f.s.Sync(ctx, f.unit, v.ID); e != nil {
			t.Fatal(e)
		}
		return v
	}
	base := save()
	b, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	var url string
	var ca []byte
	if e = f.s.db.QueryRow("SELECT url,ca FROM account WHERE id=1").Scan(&url, &ca); e != nil {
		t.Fatal(e)
	}
	code, e := f.nas.Issue(f.unit, "sync")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = b.Pair(ctx, url, "second", code, ca); e != nil {
		t.Fatal(e)
	}
	from := filepath.Join(t.TempDir(), "work")
	if _, e = b.CheckoutProject(ctx, f.unit, from); e != nil {
		t.Fatal(e)
	}
	write(from, "local.txt", "my edit")
	write(from, "extra.txt", "unpublished")
	write(from, ".git/HEAD", "my ref")
	write(f.source, "docs/a.md", "received")
	write(f.source, "added.txt", "new")
	if e = os.Remove(filepath.Join(f.source, "remove.txt")); e != nil {
		t.Fatal(e)
	}
	head := save()
	write(from, "docs/a.md", "both changed")
	conflict, e := b.PreviewReceive(ctx, f.unit)
	if e != nil || len(conflict.Conflicts) != 1 {
		t.Fatal(conflict, e)
	}
	if _, e = b.ApplyReceive(ctx, f.unit, conflict.Token); e == nil {
		t.Fatal("applied conflict")
	}
	requireFile(from, "docs/a.md", "both changed")
	write(from, "docs/a.md", "old")
	write(from, "ADDED.TXT", "new")
	alias, e := b.PreviewReceive(ctx, f.unit)
	if e != nil || len(alias.Conflicts) == 0 {
		t.Fatal("accepted a name alias of an unrelated local file", alias, e)
	}
	if e = os.Remove(filepath.Join(from, "ADDED.TXT")); e != nil {
		t.Fatal(e)
	}
	plan, e := b.PreviewReceive(ctx, f.unit)
	if e != nil || len(plan.Conflicts) != 0 || len(plan.Changes) != 3 {
		t.Fatal(plan, e)
	}
	if _, e = b.ApplyReceive(ctx, f.unit, conflict.Token); e == nil {
		t.Fatal("accepted stale plan")
	}
	// Interrupt after a real file swap but before its progress row is updated.
	j, e := b.startReceive(ctx, f.unit, plan.Token)
	if e != nil {
		t.Fatal(e)
	}
	// Simulate a stop between hard links and completion of the preparation.
	if _, e = b.db.Exec("UPDATE receive_journal SET step=-1 WHERE unit=?", f.unit); e != nil {
		t.Fatal(e)
	}
	missingBackup := filepath.Join(j.Plan.Backup, "originals", "remove.txt")
	if e = os.Remove(missingBackup); e != nil {
		t.Fatal(e)
	}
	if e = b.prepareReceiveBackups(ctx, j); e != nil {
		t.Fatal(e)
	}
	requireFile(j.Plan.Backup, "originals/remove.txt", "remove me")
	root, e := os.OpenRoot(from)
	if e != nil {
		t.Fatal(e)
	}
	archive, e := os.OpenRoot(j.Plan.Backup)
	if e != nil {
		t.Fatal(e)
	}
	if e = j.applyFile(context.Background(), root, archive, 0); e != nil {
		t.Fatal(e)
	}
	root.Close()
	archive.Close()
	if _, e = b.Snapshot(ctx, f.unit, "during receive"); e == nil {
		t.Fatal("captured partial receive")
	}
	resume, e := b.PreviewReceive(ctx, f.unit)
	if e != nil || !resume.Pending || resume.Token != plan.Token {
		t.Fatal(resume, e)
	}
	done, e := b.ApplyReceive(ctx, f.unit, plan.Token)
	if e != nil {
		t.Fatal(e)
	}
	requireFile(from, "docs/a.md", "received")
	requireFile(from, "added.txt", "new")
	requireFile(from, "local.txt", "my edit")
	requireFile(from, "extra.txt", "unpublished")
	requireFile(from, ".git/HEAD", "my ref")
	if _, e = os.Stat(filepath.Join(from, "remove.txt")); !os.IsNotExist(e) {
		t.Fatal(e)
	}
	if done.Base != base.ID || done.Head != head.ID {
		t.Fatal(done)
	}
	binding, e := b.binding(ctx, f.unit)
	if e != nil || *binding.Base != head.ID {
		t.Fatal(binding, e)
	}
	preview, e := b.PreviewReceive(ctx, f.unit)
	if e != nil || preview.Base != preview.Head {
		t.Fatal(preview, e)
	}
	// Real originals from the first revision retain their inode and remain readable.
	if done.Backup == "" {
		t.Fatal("missing recovery copy")
	}
	requireFile(done.Backup, "originals/docs/a.md", "old")
	requireFile(done.Backup, "originals/remove.txt", "remove me")
	// Interrupt after moving the original; an external editor then writes a
	// different file at its path. Neither continuing nor ending may overwrite it.
	write(f.source, "added.txt", "changed on NAS")
	save()
	p2, e := b.PreviewReceive(ctx, f.unit)
	if e != nil || len(p2.Changes) != 1 {
		t.Fatal(p2, e)
	}
	j, e = b.startReceive(ctx, f.unit, p2.Token)
	if e != nil {
		t.Fatal(e)
	}
	tmp := fmt.Sprintf(".moonfox-%s-0.old", j.Nonce)
	if e = os.Rename(filepath.Join(from, "added.txt"), filepath.Join(from, tmp)); e != nil {
		t.Fatal(e)
	}
	write(from, "added.txt", "editor saved")
	if _, e = b.ApplyReceive(ctx, f.unit, p2.Token); e == nil {
		t.Fatal("overwrote concurrent save")
	}
	ended, e := b.EndReceive(ctx, f.unit, p2.Token)
	if e != nil {
		t.Fatal(e)
	}
	requireFile(from, "added.txt", "editor saved")
	requireFile(ended.Backup, "originals/added.txt", "new")
	if _, e = os.Lstat(filepath.Join(from, tmp)); !os.IsNotExist(e) {
		t.Fatal("temporary file left in worktree", e)
	}
	binding, e = b.binding(ctx, f.unit)
	if e != nil || *binding.Base != head.ID {
		t.Fatal("changed base after ending interrupted receive", binding, e)
	}

	// Restore exactly the last accepted revision, using freshly written local
	// timestamps. The next scheduled scan must not publish a duplicate.
	for _, rel := range []string{"extra.txt", ".git/HEAD", ".git"} {
		if e = os.Remove(filepath.Join(from, rel)); e != nil {
			t.Fatal(e)
		}
	}
	write(from, "local.txt", "start")
	write(from, "added.txt", "new")
	first, e := b.captureSnapshot(ctx, f.unit, "", true)
	if e != nil || first.ID != "" {
		t.Fatal("created a duplicate for the received head", first, e)
	}
	write(from, "local.txt", "legitimate edit")
	next, e := b.captureSnapshot(ctx, f.unit, "", true)
	if e != nil || next.ID == "" || next.Parent == nil || *next.Parent != head.ID {
		t.Fatal("lost an edit after receiving the head", next, e)
	}
}
