package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A checkpoint contains verified regular-file bodies only. Each retry starts
// with a fresh private work tree and rechecks NAS membership and every reused
// body's digest. No directory, link, mode or mtime is accepted from the cache.
type restoreParts struct{ dir string }

func (r *Remote) partsFor(unit, snapshot, member, dst string) restoreParts {
	if r.stateHome == "" {
		return restoreParts{}
	}
	key := sha256.Sum256([]byte(strings.Join([]string{r.base, unit, snapshot, member, dst}, "\x00")))
	root := filepath.Join(r.stateHome, "restore-parts")
	dir := filepath.Join(root, hex.EncodeToString(key[:]))
	// Keep interrupted jobs for seven days. Discard only our own hash-named
	// directories, and never traverse a link or remove the current job.
	now := time.Now()
	entries, _ := os.ReadDir(root)
	for _, entry := range entries {
		if !entry.IsDir() || len(entry.Name()) != 64 || entry.Name() == filepath.Base(dir) {
			continue
		}
		if _, err := hex.DecodeString(entry.Name()); err != nil {
			continue
		}
		if st, err := entry.Info(); err == nil && now.Sub(st.ModTime()) > 7*24*time.Hour {
			_ = os.RemoveAll(filepath.Join(root, entry.Name()))
		}
	}
	return restoreParts{dir}
}

func (p restoreParts) path(digest string) string {
	if p.dir == "" || len(digest) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return ""
	}
	return filepath.Join(p.dir, digest)
}

type checkpointReader struct {
	io.Reader
	failed bool
}

func (r *checkpointReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if err != nil && !errors.Is(err, io.EOF) {
		r.failed = true
	}
	return n, err
}

func (p restoreParts) reuse(ctx context.Context, f *os.File, size int64, digest string) (bool, error) {
	name := p.path(digest)
	if name == "" {
		return false, nil
	}
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return false, nil
	}
	src, err := os.Open(name)
	if err != nil {
		return false, nil
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil || !os.SameFile(st, info) {
		return false, nil
	}
	h := sha256.New()
	reader := &checkpointReader{Reader: src}
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(contextReader{ctx, reader}, size+1))
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil && !reader.failed {
		return false, err
	}
	if err == nil && n == size && hex.EncodeToString(h.Sum(nil)) == digest {
		return true, nil
	}
	// A stale or damaged checkpoint can be recovered from the authoritative NAS.
	_ = os.Remove(name)
	if err = f.Truncate(0); err != nil {
		return false, err
	}
	_, err = f.Seek(0, io.SeekStart)
	return false, err
}

func (p restoreParts) remember(ctx context.Context, file, digest string) {
	name := p.path(digest)
	if name == "" {
		return
	}
	if err := os.MkdirAll(p.dir, 0700); err != nil {
		return
	}
	if err := os.Link(file, name); err == nil || errors.Is(err, os.ErrExist) {
		return
	}
	// On a different volume a hardlink is impossible. A cache write is
	// best-effort so lack of cache space cannot veto a verified restore.
	src, err := os.Open(file)
	if err != nil {
		return
	}
	defer src.Close()
	tmp, err := os.CreateTemp(p.dir, ".part-")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, contextReader{ctx, src})
	closeErr := tmp.Close()
	if err == nil && closeErr == nil {
		_ = publishNew(tmp.Name(), name)
	}
}

func (p restoreParts) finish() {
	if p.dir != "" {
		_ = os.RemoveAll(p.dir)
	}
}

func (t *restoreTree) restoreFile(ctx context.Context, item entry, local string, f *os.File) error {
	reused, err := t.parts.reuse(ctx, f, *item.Size, item.Digest)
	if err == nil && !reused {
		err = t.remote.downloadTo(ctx, t.progress, t.unit, t.snapshot, item.Path, f, *item.Size, item.Digest, t.limit)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = restoreTime(local, item.Mtime); err != nil {
		return err
	}
	if !reused {
		t.parts.remember(ctx, local, item.Digest)
	}
	return nil
}
