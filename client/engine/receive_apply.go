package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
)

type receiveJournal struct {
	Plan                                        ReceivePlan
	Head                                        checkoutRecord
	Generation, RootMarker, BackupMarker, Nonce string
}

func (s *Store) lockReceive(ctx context.Context, unit string) (activityLocks, error) {
	if err := validID(unit); err != nil {
		return nil, err
	}
	g, err := s.localLock(false)
	if err != nil {
		return nil, err
	}
	p, err := s.rawProjectLock(unit, true)
	if err != nil {
		g.Close()
		return nil, err
	}
	return activityLocks{g, p}, nil
}
func (s *Store) readReceive(ctx context.Context, unit string) (receiveJournal, int, error) {
	var j receiveJournal
	var n int
	var raw []byte
	err := s.db.QueryRowContext(ctx, "SELECT payload,step FROM receive_journal WHERE unit=?", unit).Scan(&raw, &n)
	if err == nil {
		err = json.Unmarshal(raw, &j)
	}
	return j, n, err
}

func writeReceiveFile(f *os.File, exec bool, write func() error) error {
	e := write()
	if e == nil && exec {
		e = f.Chmod(0700)
	}
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e != nil {
		return e
	}
	return closeErr
}
func (s *Store) startReceive(ctx context.Context, unit, token string) (receiveJournal, error) {
	var j receiveJournal
	r, err := s.Remote(ctx)
	if err != nil {
		return j, err
	}
	p, head, err := s.receivePlan(ctx, unit, r)
	if err != nil {
		return j, err
	}
	if token == "" || p.Token != token || len(p.Conflicts) > 0 {
		return j, errors.New("原目录接收计划已变化或含冲突，请重新预览")
	}
	p.Backup, err = os.MkdirTemp(filepath.Dir(p.Source), ".moonfox-receive-")
	if err != nil {
		return j, err
	}
	// The directory is private and contains verified incoming copies before any
	// working file is changed. Original inodes will be kept here for recovery.
	committed := false
	defer func() {
		if !committed {
			os.RemoveAll(p.Backup)
		}
	}()
	backupMarker, err := directoryMarkerAt(p.Backup)
	if err != nil {
		return j, err
	}
	for i, op := range p.Changes {
		if op.After == nil || op.Action == "已有相同结果" {
			continue
		}
		dst := filepath.Join(p.Backup, fmt.Sprintf("incoming-%d", i))
		f, e := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return j, e
		}
		e = writeReceiveFile(f, op.After.Exec, func() error {
			resp, e := r.request(ctx, "GET", "/units/"+unit+"/content", url.Values{"snapshotId": {p.Head}, "path": {op.Path}}, nil, "")
			if e != nil {
				return e
			}
			defer resp.Body.Close()
			if resp.Header.Get("ETag") != "\""+op.After.Digest+"\"" {
				return errors.New("NAS 返回的成员摘要与接收版本不一致")
			}
			_, e = copyVerified(f, resp, op.After.Size)
			return e
		})
		if e != nil {
			return j, e
		}
	}
	j = receiveJournal{p, head, p.generation, p.marker, backupMarker, newID()}
	raw, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return j, err
	}
	f, err := os.OpenFile(filepath.Join(p.Backup, "receive.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return j, err
	}
	if err = writeReceiveFile(f, false, func() error { _, e := f.Write(raw); return e }); err != nil {
		return j, err
	}
	if err = syncDirectory(p.Backup); err != nil {
		return j, err
	}
	if err = syncDirectory(filepath.Dir(p.Backup)); err != nil {
		return j, err
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO receive_journal(unit,payload,step) VALUES(?,?,-1)", unit, raw)
	committed = err == nil
	if err == nil {
		err = s.prepareReceiveBackups(ctx, j)
	}
	return j, err
}

// Persist the journal before creating any hard links to working files.
// A restart while staging originals can retry this phase without touching
// user paths, even when only some of the links reached disk.
func (s *Store) prepareReceiveBackups(ctx context.Context, j receiveJournal) error {
	p := j.Plan
	if v, err := directoryMarkerAt(p.Source); err != nil || v != j.RootMarker {
		return errors.New("原目录已被替换")
	}
	if v, err := directoryMarkerAt(p.Backup); err != nil || v != j.BackupMarker {
		return errors.New("接收副本目录已被替换")
	}
	root, err := os.OpenRoot(p.Source)
	if err != nil {
		return err
	}
	defer root.Close()
	dirs := map[string]bool{}
	for _, op := range p.Changes {
		if err = ctx.Err(); err != nil {
			return err
		}
		if op.Before == nil || op.Action == "已有相同结果" {
			continue
		}
		parent, identity, e := receiveParent(root, op.Path)
		if e != nil {
			return e
		}
		original, e := parent.Lstat(path.Base(op.Path))
		parent.Close()
		if e != nil || identity != op.ParentMarker || !original.Mode().IsRegular() {
			return errors.New("原文件或目录已改变，请结束接收后重新预览")
		}
		backupPath := filepath.Join(p.Backup, "originals", filepath.FromSlash(op.Path))
		if e = os.MkdirAll(filepath.Dir(backupPath), 0700); e != nil {
			return e
		}
		if e = os.Link(filepath.Join(p.Source, filepath.FromSlash(op.Path)), backupPath); e != nil && !errors.Is(e, os.ErrExist) {
			return fmt.Errorf("无法在同一卷保留原件 %s：%w", op.Path, e)
		}
		saved, e := os.Lstat(backupPath)
		if e != nil || !os.SameFile(original, saved) || !saved.Mode().IsRegular() {
			return errors.New("建立恢复副本时本机原件被替换，请结束接收后重新预览")
		}
		for dir := filepath.Dir(backupPath); ; dir = filepath.Dir(dir) {
			if dirs[dir] {
				break
			}
			dirs[dir] = true
			if dir == p.Backup {
				break
			}
		}
	}
	for d := range dirs {
		if err = syncDirectory(d); err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx, "UPDATE receive_journal SET step=0 WHERE unit=? AND step=-1", p.Unit)
	return err
}

func (j receiveJournal) applyFile(ctx context.Context, root, archive *os.Root, i int) error {
	op := j.Plan.Changes[i]
	dir, marker, err := receiveParent(root, op.Path)
	if err != nil {
		return err
	}
	defer dir.Close()
	if marker != op.ParentMarker {
		return fmt.Errorf("目标文件夹已更换，请检查 %s", op.Path)
	}
	name := path.Base(op.Path)
	current, err := receiveState(ctx, dir, name)
	if err != nil {
		return err
	}
	if op.Action == "已有相同结果" {
		if !sameReceiveFile(current, op.After) {
			return errors.New("预览后本机文件已改变")
		}
		return nil
	}
	oldName := fmt.Sprintf(".moonfox-%s-%d.old", j.Nonce, i)
	newName := fmt.Sprintf(".moonfox-%s-%d.new", j.Nonce, i)
	backupName := filepath.Join("originals", filepath.FromSlash(op.Path))
	old, err := receiveState(ctx, dir, oldName)
	if err != nil {
		return err
	}
	if old == nil && op.Before != nil && current != nil && !sameReceiveFile(current, op.After) {
		if !sameReceiveFile(current, op.Before) {
			return errors.New("本机内容已改变，原件已保留")
		}
		orig, e := archive.Lstat(backupName)
		if e != nil {
			return e
		}
		target, e := dir.Lstat(name)
		if e != nil || !os.SameFile(target, orig) {
			return errors.New("本机原文件已被替换，请重新预览")
		}
		if err = dir.Rename(name, oldName); err != nil {
			return err
		}
		old, err = receiveState(ctx, dir, oldName)
		if err != nil {
			return err
		}
		current = nil
	}
	if op.Before != nil && current == nil && old == nil && op.After != nil {
		return errors.New("本机在接收期间移除了该文件，原件已经备存")
	}
	if old != nil {
		if !sameReceiveFile(old, op.Before) {
			// Do not replace a new occupant that arrived after the move.
			if current == nil {
				_ = dir.Link(oldName, name)
			}
			return fmt.Errorf("接收期间本机文件发生变化，原件保留为 %s", filepath.Join(dir.Name(), oldName))
		}
		a, e := archive.Lstat(backupName)
		if e != nil {
			return e
		}
		b, e := dir.Lstat(oldName)
		if e != nil {
			return e
		}
		if !os.SameFile(a, b) {
			if current == nil {
				_ = dir.Link(oldName, name)
			}
			return errors.New("原件恢复副本身份有变化，已停止接收")
		}
	}
	// Once a backup was made, a missing destination means the swap was interrupted.
	if !sameReceiveFile(current, op.After) {
		if current != nil {
			return errors.New("路径已被其他文件占用，已保留两份原件")
		}
		if op.After != nil {
			staged := fmt.Sprintf("incoming-%d", i)
			if v, e := receiveState(ctx, archive, staged); e != nil || !sameReceiveFile(v, op.After) {
				return errors.New("暂存的 NAS 文件已改变，请检查接收副本")
			}
			existing, e := receiveState(ctx, dir, newName)
			if e != nil {
				return e
			}
			if existing != nil && !sameReceiveFile(existing, op.After) {
				// Preserve a partial or independently modified temporary file before retrying.
				spare := fmt.Sprintf("%s.partial-%s", newName, newID())
				if e = dir.Rename(newName, spare); e != nil {
					return e
				}
				if e = parkReceiveTemp(dir, archive, spare, spare); e != nil {
					return e
				}
				existing = nil
			}
			if existing == nil {
				dst, e := dir.OpenFile(newName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if e != nil {
					return e
				}
				e = writeReceiveFile(dst, op.After.Exec, func() error {
					src, e := openCodexFile(archive, staged)
					if e != nil {
						return e
					}
					defer src.Close()
					_, e = io.Copy(dst, contextReader{ctx, src})
					return e
				})
				if e != nil {
					_ = dir.Remove(newName)
					return e
				}
			}
			stagedState, e := receiveState(ctx, dir, newName)
			if e != nil || !sameReceiveFile(stagedState, op.After) {
				return errors.New("暂存的接收文件未通过摘要检查")
			}
			if err = dir.Link(newName, name); err != nil {
				return err
			}
		}
	}
	if tmp, e := dir.Lstat(newName); e == nil {
		dest, e := dir.Lstat(name)
		if e != nil || !os.SameFile(tmp, dest) {
			return errors.New("接收期间目标路径已更换，已保留临时文件")
		}
		if err = dir.Remove(newName); err != nil {
			return err
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if old != nil {
		if err = dir.Remove(oldName); err != nil {
			return err
		}
	}
	return syncDirectory(dir.Name())
}

func (s *Store) ApplyReceive(ctx context.Context, unit, token string) (ReceivePlan, error) {
	var p ReceivePlan
	locks, err := s.lockReceive(ctx, unit)
	if err != nil {
		return p, err
	}
	defer locks.Close()
	j, step, err := s.readReceive(ctx, unit)
	if errors.Is(err, sql.ErrNoRows) {
		j, err = s.startReceive(ctx, unit, token)
	}
	if err != nil {
		return p, err
	}
	p = j.Plan
	if token == "" || token != p.Token {
		return p, errors.New("请先预览当前接收计划")
	}
	b, err := s.binding(ctx, unit)
	if err != nil {
		return p, err
	}
	if b.Base == nil || *b.Base != p.Base || b.Path != p.Source || b.generation != j.Generation {
		return p, errors.New("原目录绑定已改变，已保留接收副本")
	}
	root, err := os.OpenRoot(p.Source)
	if err != nil {
		return p, err
	}
	defer root.Close()
	archive, err := os.OpenRoot(p.Backup)
	if err != nil {
		return p, err
	}
	defer archive.Close()
	for _, item := range []struct {
		root   *os.Root
		marker string
	}{{root, j.RootMarker}, {archive, j.BackupMarker}} {
		f, e := item.root.Open(".")
		if e != nil {
			return p, e
		}
		marker, e := directoryMarker(f)
		f.Close()
		if e != nil || marker != item.marker {
			return p, errors.New("接收目录身份有变化，请检查原路径与恢复副本")
		}
	}
	if step < 0 {
		if err = s.prepareReceiveBackups(ctx, j); err != nil {
			return p, err
		}
		step = 0
	}
	for i := step; i < len(p.Changes); i++ {
		if err = j.applyFile(ctx, root, archive, i); err != nil {
			return p, fmt.Errorf("%s：%w（原件保留目录 %s）", p.Changes[i].Path, err, p.Backup)
		}
		if _, err = s.db.ExecContext(ctx, "UPDATE receive_journal SET step=? WHERE unit=?", i+1, unit); err != nil {
			return p, err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	upd, err := tx.ExecContext(ctx, "UPDATE bindings SET base=?,generation=? WHERE unit=? AND generation=? AND base=? AND path=?", p.Head, newID(), unit, j.Generation, p.Base, p.Source)
	if err != nil {
		return p, err
	}
	n, err := upd.RowsAffected()
	if err != nil || n != 1 {
		return p, errors.New("绑定在接收期间发生变化")
	}
	rec, err := json.Marshal(j.Head.Receipt)
	if err != nil {
		return p, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO snapshots VALUES(?,?,?,?,?,?,?,'published',?) ON CONFLICT(id) DO NOTHING", p.Head, unit, j.Head.Parent, j.Head.Root, j.Head.Label, j.Head.Captured, newID(), rec); err != nil {
		return p, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO project_proofs VALUES(?,?,?,?)", unit, p.Head, j.Head.ContentDigest, j.Head.ContentDigest); err != nil {
		return p, err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM checkout_base WHERE unit=?", unit); err != nil {
		return p, err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM git_status_cache WHERE unit=?", unit); err != nil {
		return p, err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM receive_journal WHERE unit=?", unit); err != nil {
		return p, err
	}
	if err = tx.Commit(); err != nil {
		return p, err
	}
	for i := range p.Changes {
		_ = archive.Remove(fmt.Sprintf("incoming-%d", i))
	}
	return p, nil
}

// Keep the exact inode (including any changes made through an open handle).
// The only cross-directory write is into the private recovery directory.
func parkReceiveTemp(dir, archive *os.Root, name, backup string) error {
	st, e := dir.Lstat(name)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("接收临时路径已改变：%s", name)
	}
	if e = os.Link(filepath.Join(dir.Name(), name), filepath.Join(archive.Name(), backup)); e != nil && !errors.Is(e, os.ErrExist) {
		return e
	}
	meta, e := archive.Lstat(backup)
	if e != nil || !os.SameFile(st, meta) {
		return errors.New("无法确认接收副本身份")
	}
	if e = syncDirectory(archive.Name()); e != nil {
		return e
	}
	return dir.Remove(name)
}

// Ending an interrupted receive keeps the previously accepted base and all
// current user files. Applied changes remain ordinary local edits.
func (s *Store) EndReceive(ctx context.Context, unit, token string) (ReceivePlan, error) {
	locks, err := s.lockReceive(ctx, unit)
	if err != nil {
		return ReceivePlan{}, err
	}
	defer locks.Close()
	j, i, err := s.readReceive(ctx, unit)
	p := j.Plan
	if err != nil {
		return p, err
	}
	if token == "" || token != p.Token {
		return p, errors.New("接收任务已改变，请重新预览")
	}
	root, err := os.OpenRoot(p.Source)
	if err != nil {
		return p, err
	}
	defer root.Close()
	if v, e := directoryMarkerAt(p.Source); e != nil || v != j.RootMarker {
		return p, errors.New("原目录已被替换")
	}
	archive, err := os.OpenRoot(p.Backup)
	if err != nil {
		return p, err
	}
	defer archive.Close()
	if v, e := directoryMarkerAt(p.Backup); e != nil || v != j.BackupMarker {
		return p, errors.New("接收副本目录已被替换")
	}
	if i >= 0 && i < len(p.Changes) {
		op := p.Changes[i]
		dir, marker, e := receiveParent(root, op.Path)
		if e != nil {
			return p, e
		}
		defer dir.Close()
		if marker != op.ParentMarker {
			return p, errors.New("受影响的文件夹已被替换，请先还原文件夹位置")
		}
		name := path.Base(op.Path)
		old := fmt.Sprintf(".moonfox-%s-%d.old", j.Nonce, i)
		if _, e := dir.Lstat(old); e == nil {
			if _, e = dir.Lstat(name); errors.Is(e, os.ErrNotExist) {
				if e = dir.Link(old, name); e != nil {
					return p, e
				}
			}
			if e = parkReceiveTemp(dir, archive, old, fmt.Sprintf("interrupted-original-%d", i)); e != nil {
				return p, e
			}
		} else if !errors.Is(e, os.ErrNotExist) {
			return p, e
		}
		temp := fmt.Sprintf(".moonfox-%s-%d.new", j.Nonce, i)
		if e = parkReceiveTemp(dir, archive, temp, fmt.Sprintf("interrupted-incoming-%d", i)); e != nil {
			return p, e
		}
		if e = syncDirectory(dir.Name()); e != nil {
			return p, e
		}
	}
	// Keep the recovery links even if the user renamed or removed the live
	// file while cancellation was in progress. The recovery directory is shown
	// to the user, who may discard it after reviewing their working files.
	_, err = s.db.ExecContext(ctx, "DELETE FROM receive_journal WHERE unit=?", unit)
	return p, err
}
