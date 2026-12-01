package server

import (
	"errors"
	"io"
	"net/http"
	"os"

	"kirius.local/kiriusdrive/internal/objectfmt"
)

// Used after checking the reference belongs to the requested snapshot or
// upload. Distinguish a missing object from a transient disk read failure.
func (s *Store) readForAudit(o objectfmt.Ref) ([]byte, error) {
	b, err := s.readForFormat(o)
	if errors.Is(err, os.ErrNotExist) {
		return nil, &objectfmt.IntegrityError{Ref: o}
	}
	return b, err
}

func (s *Store) damagedProblem(err error) error {
	var damaged *objectfmt.IntegrityError
	if !errors.As(err, &damaged) {
		return err
	}
	s.damagedObjects.Store(damaged.Ref, true)
	return &problem{409, "STORED_OBJECT_DAMAGED", "NAS 数据块缺失或校验失败", "repair_object", []objectfmt.Ref{damaged.Ref}}
}

func (s *Store) repairObject(w http.ResponseWriter, r *http.Request, dev string) error {
	unit, snapshot := r.PathValue("unitId"), r.PathValue("snapshotId")
	ref := objectfmt.Ref{Kind: r.URL.Query().Get("kind"), Digest: r.PathValue("digest")}
	if err := s.access(unit, dev, true); err != nil {
		return err
	}
	if !validID.MatchString(snapshot) || !goodRef(ref) {
		return bad("invalid snapshot or object")
	}
	if r.ContentLength > blockMax {
		return large()
	}
	// Do not hold the GC fence while a slow sender is transferring the body.
	b, err := io.ReadAll(io.LimitReader(r.Body, blockMax+1))
	if err != nil {
		return err
	}
	if len(b) > blockMax {
		return large()
	}
	if hash(b) != ref.Digest {
		return invalid("repair digest mismatch")
	}
	s.objectUse.RLock()
	defer s.objectUse.RUnlock()
	var visible bool
	if err = s.db.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM visible_refs WHERE unit=? AND snapshot=? AND kind=? AND digest=?)`, unit, snapshot, ref.Kind, ref.Digest).Scan(&visible); err != nil {
		return err
	}
	if !visible {
		return absent()
	}
	if err = s.access(unit, dev, true); err != nil {
		return err
	}
	if err = s.install(ref, b); err != nil {
		return err
	}
	s.damagedObjects.Delete(ref)
	w.WriteHeader(http.StatusNoContent)
	return nil
}
