package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"

	"kirius.local/kiriusdrive/internal/objectfmt"
)

// Keep the operation and its confirmation payload bounded. Further batches
// require a fresh preview. Each chunk is at most objectfmt.ChunkSize bytes.
const spaceBatchLimit = 8192

type spacePlan struct {
	Objects   int    `json:"objects"`
	Bytes     int64  `json:"bytes"`
	Later     int    `json:"later"`
	MergeBase int    `json:"mergeBase"`
	Shared    int    `json:"shared"`
	InFlight  int    `json:"inFlight"`
	Token     string `json:"token"`
	digests   []string
}

// A hidden base still participates in three-way comparison. Tree and file
// descriptors, and chunks small enough to be used by allowText, are kept.
// All merged winners come from a visible branch/head or an explicit edit.
const spaceClass = `CASE
 WHEN c.kind!='chunk' THEN 'base'
 WHEN EXISTS(SELECT 1 FROM refs r WHERE r.kind=c.kind AND r.digest=c.digest AND
   (r.unit!=:unit OR NOT EXISTS(SELECT 1 FROM snapshot_tombstones t WHERE t.unit=r.unit AND t.snapshot=r.snapshot)
    OR EXISTS(SELECT 1 FROM holds h WHERE h.unit=r.unit AND h.snapshot=r.snapshot AND h.released=0))) THEN 'shared'
 WHEN EXISTS(SELECT 1 FROM offers o JOIN uploads u ON u.id=o.upload
   WHERE o.kind=c.kind AND o.digest=c.digest AND (u.receipt IS NULL OR u.unit!=:unit)) THEN 'inflight'
 ELSE 'inspect' END`

func (s *Store) planSpace(ctx context.Context, unit, device string) (spacePlan, error) {
	var p spacePlan
	rows, err := s.db.QueryContext(ctx, `WITH candidates AS
 (SELECT DISTINCT r.kind,r.digest FROM snapshot_tombstones t JOIN refs r
 ON r.unit=t.unit AND r.snapshot=t.snapshot WHERE t.unit=:unit)
 SELECT c.kind,c.digest,`+spaceClass+`,CASE WHEN c.kind='chunk' THEN coalesce((SELECT min(o.size) FROM offers o
 WHERE o.kind=c.kind AND o.digest=c.digest AND o.ready=2),0) ELSE 0 END FROM candidates c ORDER BY c.kind,c.digest`, sql.Named("unit", unit))
	if err != nil {
		return p, err
	}
	defer rows.Close()
	digests := sha256.New()
	fmt.Fprintf(digests, "%s/%s\n", unit, device)
	for rows.Next() {
		var ref objectfmt.Ref
		var reason string
		var uploadedSize int64
		if err = rows.Scan(&ref.Kind, &ref.Digest, &reason, &uploadedSize); err != nil {
			return p, err
		}
		switch reason {
		case "base":
			p.MergeBase++
		case "shared":
			p.Shared++
		case "inflight":
			p.InFlight++
		default:
			if uploadedSize <= mergeTextLimit {
				p.MergeBase++
				continue
			}
			if !goodRef(ref) {
				return p, fmt.Errorf("历史对象索引包含无效引用")
			}
			st, err := os.Lstat(s.path(ref))
			if err != nil {
				return p, fmt.Errorf("历史对象 %s 无法读取：%w", ref.Digest, err)
			}
			if !st.Mode().IsRegular() || st.Size() > objectfmt.ChunkSize {
				return p, fmt.Errorf("历史对象 %s 存储状态异常", ref.Digest)
			}
			if st.Size() != uploadedSize {
				return p, fmt.Errorf("历史数据块 %s 长度与上传记录不符", ref.Digest)
			}
			if len(p.digests) >= spaceBatchLimit {
				p.Later++
				continue
			}
			p.digests = append(p.digests, ref.Digest)
			p.Objects++
			p.Bytes += st.Size()
			fmt.Fprintf(digests, "%s/%d\n", ref.Digest, st.Size())
		}
	}
	p.Token = hex.EncodeToString(digests.Sum(nil))
	return p, rows.Err()
}

func (s *Store) historySpace(w http.ResponseWriter, r *http.Request, dev string) error {
	unit, ctx := r.PathValue("unitId"), r.Context()
	apply := r.Method == http.MethodPost
	if err := s.access(unit, dev, apply); err != nil {
		return err
	}
	var confirm struct {
		Token string `json:"planToken"`
	}
	if apply {
		if err := decode(r, &confirm, 4096); err != nil {
			return err
		}
	}
	// The directory stats need no database writer lock.
	p, err := s.planSpace(ctx, unit, dev)
	if err != nil {
		return err
	}
	if !apply {
		return reply(w, 200, p)
	}
	if confirm.Token != p.Token || len(p.digests) == 0 {
		return conflict("可回收范围已变化或为空，请重新预览")
	}
	raw, err := json.Marshal(p.digests)
	if err != nil {
		return err
	}
	s.objectUse.Lock()
	defer s.objectUse.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = timelineHead(ctx, tx, unit, dev, true); err != nil {
		return err
	}
	// Recheck every reviewed digest under the write lock. This also catches a
	// newly registered offer after the filesystem scan. No unreviewed object
	// is added even if more versions were hidden in the meantime.
	var eligible int
	err = tx.QueryRowContext(ctx, `WITH selected AS (SELECT 'chunk' kind,value digest FROM json_each(:ids))
 SELECT count(*) FROM selected c WHERE (`+spaceClass+`)='inspect'
 AND EXISTS(SELECT 1 FROM refs r JOIN snapshot_tombstones t ON t.unit=r.unit AND t.snapshot=r.snapshot
 WHERE r.unit=:unit AND r.kind=c.kind AND r.digest=c.digest)`, sql.Named("ids", string(raw)), sql.Named("unit", unit)).Scan(&eligible)
	if err != nil {
		return err
	}
	if eligible != p.Objects {
		return conflict("对象已被其他版本或传输使用，请重新预览")
	}
	if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO removed_library_objects SELECT 'chunk',value FROM json_each(?)", string(raw)); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM refs WHERE unit=? AND kind='chunk' AND digest IN (SELECT value FROM json_each(?))
 AND snapshot IN(SELECT snapshot FROM snapshot_tombstones WHERE unit=?)`, unit, string(raw), unit); err != nil {
		return err
	}
	// Completed upload bodies already have an immutable receipt. Their old
	// negotiation rows would otherwise indefinitely pin the reviewed object.
	if _, err = tx.ExecContext(ctx, `DELETE FROM offers WHERE kind='chunk' AND digest IN(SELECT value FROM json_each(?))
 AND upload IN(SELECT id FROM uploads WHERE unit=? AND receipt IS NOT NULL)`, string(raw), unit); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return reply(w, 200, fields{"queued": p.Objects, "queuedBytes": p.Bytes})
}
