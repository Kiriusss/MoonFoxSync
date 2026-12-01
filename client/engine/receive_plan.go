package engine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"runtime"
	"sort"
	"strings"

	"kirius.local/kiriusdrive/internal/portable"
)

type receiveFile struct {
	Digest string
	Size   int64
	Exec   bool
}
type receiveOp struct {
	Path          string `json:"path"`
	Action        string `json:"action"`
	Before, After *receiveFile
	ParentMarker  string
}
type ReceivePlan struct {
	Unit               string      `json:"unit"`
	Source             string      `json:"source"`
	Base               string      `json:"base"`
	Head               string      `json:"head"`
	Changes            []receiveOp `json:"changes"`
	Conflicts          []string    `json:"conflicts"`
	Token              string      `json:"token"`
	Pending            bool        `json:"pending"`
	Backup             string      `json:"backup,omitempty"`
	marker, generation string
}

func regularState(v entry) (*receiveFile, error) {
	if v.Kind == "" {
		return nil, nil
	}
	if v.Kind != "file" || v.Size == nil || *v.Size < 0 || len(v.Digest) != 64 {
		return nil, errors.New("涉及目录、符号链接或类型变化，请恢复到新目录")
	}
	if _, err := hex.DecodeString(v.Digest); err != nil {
		return nil, err
	}
	return &receiveFile{v.Digest, *v.Size, v.Executable}, nil
}
func sameReceiveFile(a, b *receiveFile) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Digest == b.Digest && a.Size == b.Size && (runtime.GOOS == "windows" || a.Exec == b.Exec)
}

// Keep a handle to the reviewed parent. All source mutations use simple
// basenames relative to this handle, never paths traversing a nested worktree.
func receiveParent(root *os.Root, rel string) (*os.Root, string, error) {
	if !remotePathOK(rel) || rel == "" {
		return nil, "", errors.New("路径不适用于本机")
	}
	dir := path.Dir(rel)
	parent, err := root.OpenRoot(".")
	if err != nil {
		return nil, "", err
	}
	if dir != "." {
		for _, part := range strings.Split(dir, "/") {
			info, e := parent.Lstat(part)
			if e != nil || !info.IsDir() || codexReparse(info) {
				parent.Close()
				return nil, "", errors.New("父目录已变动、缺失或为链接")
			}
			next, e := parent.OpenRoot(part)
			parent.Close()
			if e != nil {
				return nil, "", e
			}
			parent = next
			handle, e := parent.Open(".")
			if e != nil {
				parent.Close()
				return nil, "", e
			}
			actual, e := handle.Stat()
			handle.Close()
			if e != nil || !os.SameFile(actual, info) {
				parent.Close()
				return nil, "", errors.New("父目录已替换")
			}
			if _, e := parent.Lstat(".git"); !errors.Is(e, os.ErrNotExist) {
				parent.Close()
				return nil, "", errors.New("嵌套 Git 工作区单独接收")
			}
		}
	}
	f, err := parent.Open(".")
	if err != nil {
		parent.Close()
		return nil, "", err
	}
	defer f.Close()
	marker, err := directoryMarker(f)
	if err != nil {
		parent.Close()
		return nil, "", err
	}
	return parent, marker, nil
}
func receiveState(ctx context.Context, dir *os.Root, name string) (*receiveFile, error) {
	st, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || codexReparse(st) {
		return nil, errors.New("本机路径不是普通文件")
	}
	f, err := openCodexFile(dir, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	a, err := f.Stat()
	if err != nil || !os.SameFile(st, a) {
		return nil, errors.New("读取时文件已被替换")
	}
	h := sha256.New()
	n, err := io.Copy(h, contextReader{ctx, f})
	if err != nil {
		return nil, err
	}
	b, err := f.Stat()
	if err != nil || n != a.Size() || n != b.Size() || a.Mode() != b.Mode() || !a.ModTime().Equal(b.ModTime()) {
		return nil, errors.New("读取时文件已变动")
	}
	return &receiveFile{hex.EncodeToString(h.Sum(nil)), n, b.Mode().Perm()&0111 != 0}, nil
}
func (s *Store) receivePlan(ctx context.Context, unit string, r *Remote) (ReceivePlan, checkoutRecord, error) {
	p := ReceivePlan{Unit: unit, Changes: []receiveOp{}, Conflicts: []string{}}
	var head checkoutRecord
	b, err := s.binding(ctx, unit)
	if err != nil {
		return p, head, err
	}
	if b.Profile != "project" || b.Base == nil || b.LocalFilesDeleted || b.ProtectHead {
		return p, head, errors.New("需要具有已核对基线的活动项目；可先接收到新目录")
	}
	if err = s.guardWorkspace(ctx, unit); err != nil {
		return p, head, err
	}
	if _, err = checkoutPrior(ctx, s.db, unit, b.Path); err != nil {
		return p, head, err
	}
	p.Source, p.Base, p.generation = b.Path, *b.Base, b.generation
	if err = s.db.QueryRowContext(ctx, "SELECT identity FROM binding_roots WHERE unit=?", unit).Scan(&p.marker); err != nil {
		return p, head, err
	}
	marker, err := directoryMarkerAt(p.Source)
	if err != nil || marker != p.marker {
		return p, head, errors.New("绑定目录身份已变化")
	}
	var units []unitInfo
	if err = r.unitList(ctx, &units); err != nil {
		return p, head, err
	}
	for _, u := range units {
		if u.ID == unit && u.Role == "sync" && u.Head != nil {
			p.Head = *u.Head
			break
		}
	}
	if validID(p.Head) != nil {
		return p, head, errors.New("未找到有同步权限的 NAS 主线")
	}
	if err = r.call(ctx, "GET", "/units/"+unit+"/snapshots/"+p.Head, fingerprintQuery, nil, &head); err != nil {
		return p, head, err
	}
	if head.Unit != unit || head.Snapshot != p.Head || head.Outcome != "published" || len(head.ContentDigest) != 64 {
		return p, head, errors.New("NAS 主线回执无效")
	}
	if p.Base == p.Head {
		return p, head, nil
	}
	ancestors := []*string{head.MergeParent, head.Parent}
	seen := map[string]bool{}
	found := false
	for len(ancestors) > 0 {
		last := len(ancestors) - 1
		id := ancestors[last]
		ancestors = ancestors[:last]
		if id == nil || seen[*id] {
			continue
		}
		if *id == p.Base {
			found = true
			break
		}
		if validID(*id) != nil {
			return p, head, errors.New("版本父链无效")
		}
		seen[*id] = true
		var node checkoutRecord
		if err = r.call(ctx, "GET", "/units/"+unit+"/snapshots/"+*id, nil, nil, &node); err != nil {
			var api *APIError
			if errors.As(err, &api) && api.HTTP == 404 {
				continue
			}
			return p, head, err
		}
		if node.Unit != unit || node.Snapshot != *id {
			return p, head, errors.New("NAS 父版本身份发生变化")
		}
		ancestors = append(ancestors, node.MergeParent, node.Parent)
	}
	if !found {
		return p, head, errors.New("当前基线不在 NAS 主线历史中，请先合并分叉或接收到新目录")
	}
	names := map[string]bool{}
	err = r.eachPage(ctx, "/units/"+unit+"/diff", url.Values{"from": {p.Base}, "to": {p.Head}, "limit": {"256"}}, func(pg Page) error {
		for _, raw := range pg.Items {
			var c struct{ Path, OldPath string }
			if e := json.Unmarshal(raw, &c); e != nil {
				return e
			}
			for _, n := range []string{c.Path, c.OldPath} {
				if n != "" {
					if !remotePathOK(n) {
						return fmt.Errorf("本机无法接收路径 %q", n)
					}
					names[n] = true
				}
			}
		}
		return nil
	})
	if err != nil {
		return p, head, err
	}
	root, err := os.OpenRoot(b.Path)
	if err != nil {
		return p, head, err
	}
	defer root.Close()
	ordered := make([]string, 0, len(names))
	for n := range names {
		ordered = append(ordered, n)
	}
	sort.Slice(ordered, func(i, j int) bool {
		a, b := path.Dir(ordered[i]), path.Dir(ordered[j])
		if a == b {
			return ordered[i] < ordered[j]
		}
		return a < b
	})
	// Catch a new NAS name that aliases an unrelated local member, including
	// intermediate directories. Read each affected parent listing only once.
	spellings := map[string]map[string]string{}
	localSpelling := func(rel string) error {
		parent := "."
		for _, part := range strings.Split(rel, "/") {
			index, loaded := spellings[parent]
			if !loaded {
				dir, e := root.Open(parent)
				if e != nil {
					return e
				}
				names, e := dir.Readdirnames(-1)
				dir.Close()
				if e != nil {
					return e
				}
				index = map[string]string{}
				for _, n := range names {
					k := portable.Key(n)
					if prev, ok := index[k]; ok && prev != n {
						index[k] = ""
					} else {
						index[k] = n
					}
				}
				spellings[parent] = index
			}
			if actual, ok := index[portable.Key(part)]; ok && actual != part {
				return fmt.Errorf("本机同名成员大小写或 Unicode 写法不同，请接收到新目录")
			}
			parent = path.Join(parent, part)
		}
		return nil
	}
	var last string
	var before, after map[string]entry
	list := func(snap, folder string) (map[string]entry, error) {
		m := map[string]entry{}
		tree := restoreTree{remote: r, unit: unit, snapshot: snap}
		e := tree.visit(ctx, folder, func(v entry) error {
			if names[v.Path] {
				m[v.Path] = v
			}
			return nil
		})
		return m, e
	}
	for _, n := range ordered {
		folder := path.Dir(n)
		if folder != last {
			last = folder
			remoteFolder := folder
			if folder == "." {
				remoteFolder = ""
			}
			before, err = list(p.Base, remoteFolder)
			if err != nil {
				return p, head, err
			}
			after, err = list(p.Head, remoteFolder)
			if err != nil {
				return p, head, err
			}
		}
		a, z := before[n], after[n]
		if a.Kind == "directory" && z.Kind == "directory" {
			continue
		}
		old, e := regularState(a)
		if e != nil {
			p.Conflicts = append(p.Conflicts, n+" · "+e.Error())
			continue
		}
		newFile, e := regularState(z)
		if e != nil {
			p.Conflicts = append(p.Conflicts, n+" · "+e.Error())
			continue
		}
		if sameReceiveFile(old, newFile) {
			continue
		}
		parent, identity, e := receiveParent(root, n)
		if e != nil {
			p.Conflicts = append(p.Conflicts, n+" · "+e.Error())
			continue
		}
		if e = localSpelling(n); e != nil {
			parent.Close()
			p.Conflicts = append(p.Conflicts, n+" · "+e.Error())
			continue
		}
		current, e := receiveState(ctx, parent, path.Base(n))
		if e == nil && current != nil && !sameReceiveFile(current, newFile) {
			file, openErr := openCodexFile(parent, path.Base(n))
			if openErr == nil {
				openErr = checkReceiveMetadata(file)
				file.Close()
			}
			if openErr != nil {
				parent.Close()
				p.Conflicts = append(p.Conflicts, n+" · "+openErr.Error())
				continue
			}
		}
		parent.Close()
		if e != nil || (!sameReceiveFile(current, old) && !sameReceiveFile(current, newFile)) {
			p.Conflicts = append(p.Conflicts, n+" · 本机与 NAS 在同一路径有不同内容")
			continue
		}
		action := "更新"
		if old == nil {
			action = "新增"
		} else if newFile == nil {
			action = "移除"
		}
		if sameReceiveFile(current, newFile) {
			action = "已有相同结果"
		}
		p.Changes = append(p.Changes, receiveOp{n, action, old, newFile, identity})
	}
	// Detect aliases across operations even when both names are currently absent.
	aliases := map[string]string{}
	for _, op := range p.Changes {
		key := portable.Key(op.Path)
		if prev, ok := aliases[key]; ok && prev != op.Path {
			p.Conflicts = append(p.Conflicts, prev+" / "+op.Path+" · 文件名大小写或写法重合，请接收到新目录")
		}
		aliases[key] = op.Path
	}
	raw, _ := json.Marshal([]any{p, p.marker, p.generation})
	digest := sha256.Sum256(raw)
	p.Token = hex.EncodeToString(digest[:])
	return p, head, nil
}
func (s *Store) PreviewReceive(ctx context.Context, unit string) (ReceivePlan, error) {
	lock, err := s.lockReceive(ctx, unit)
	if err != nil {
		return ReceivePlan{}, err
	}
	defer lock.Close()
	j, _, err := s.readReceive(ctx, unit)
	if err == nil {
		p := j.Plan
		p.Pending = true
		return p, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ReceivePlan{}, err
	}
	r, err := s.Remote(ctx)
	if err != nil {
		return ReceivePlan{}, err
	}
	p, _, err := s.receivePlan(ctx, unit, r)
	return p, err
}
