package engine

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"slices"

	"kirius.local/kiriusdrive/internal/objectfmt"
)

// A large Codex file is eligible for an away transfer only if its published
// contents at this exact path are a prefix of the frozen candidate. Shared
// complete chunks prove their own equality. Only the old partial tail may
// require an actual byte comparison. Negotiated missing objects and the meter
// still bound the entire snapshot, including that replacement tail chunk.
func (s *Store) verifyCodexAppends(ctx context.Context, snap Snapshot, large map[string]bool) error {
	var parent string
	err := s.db.QueryRowContext(ctx, "SELECT root FROM snapshots WHERE id=? AND unit=? AND receipt IS NOT NULL", snap.Parent, snap.Unit).Scan(&parent)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrWaiting
	}
	if err != nil {
		return err
	}
	var walk func(string, string) error
	walk = func(oldDir, newDir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if oldDir == newDir {
			return nil
		}
		before := map[string]objectfmt.Entry{}
		if oldDir != "" {
			children, err := objectfmt.ReadDir(oldDir, s.readSpoolBytes)
			if err != nil {
				return err
			}
			for _, child := range children {
				before[child.Name] = child
			}
		}
		after, err := objectfmt.ReadDir(newDir, s.readSpoolBytes)
		if err != nil {
			return err
		}
		for _, child := range after {
			if err := ctx.Err(); err != nil {
				return err
			}
			previous := before[child.Name]
			if child.Kind == "directory" {
				prior := ""
				if previous.Kind == "directory" {
					prior = previous.Digest
				}
				if err := walk(prior, child.Digest); err != nil {
					return err
				}
			} else if child.Kind == "file" && large[child.Digest] {
				if previous.Kind != "file" {
					return ErrWaiting
				}
				if err := s.verifyCodexPrefix(previous.Digest, child.Digest); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(parent, snap.Root)
}

func (s *Store) verifyCodexPrefix(oldDigest, newDigest string) error {
	old, err := objectfmt.ReadFile(oldDigest, s.readSpoolBytes)
	if err != nil {
		return err
	}
	next, err := objectfmt.ReadFile(newDigest, s.readSpoolBytes)
	if err != nil {
		return err
	}
	if old.Size == 0 || next.Size <= old.Size || next.Size-old.Size > smallLimit {
		return ErrWaiting
	}
	complete := old.Size / objectfmt.ChunkSize
	if !slices.Equal(old.Chunks[:complete], next.Chunks[:complete]) {
		return ErrWaiting
	}
	if old.Size%objectfmt.ChunkSize != 0 {
		tail, err := s.load(old.Chunks[complete])
		if err != nil {
			return err
		}
		extended, err := s.load(next.Chunks[complete])
		if err != nil {
			return err
		}
		if int64(len(tail)) != old.Size%objectfmt.ChunkSize || !bytes.HasPrefix(extended, tail) {
			return ErrWaiting
		}
	}
	return nil
}
