package engine

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"kirius.local/kiriusdrive/internal/objectfmt"
)

const smallLimit int64 = 10 << 20
const dailyLimit int64 = 100 << 20

var ErrWaiting = errors.New("等待家庭网络或手动放行")

type AutoPolicy struct {
	HomeURL   string
	Interface string
	AwaySmall bool
}
type checkedTransport struct {
	base  http.RoundTripper
	check func(context.Context) error
}

func (t checkedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.check(req.Context()); err != nil {
		return nil, err
	}
	return t.base.RoundTrip(req)
}

func physicalRoute(ctx context.Context, name string, ip net.IP) (*net.Interface, net.IP, error) {
	iface, e := net.InterfaceByName(name)
	if e != nil {
		return nil, nil, ErrWaiting
	}
	if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagPointToPoint != 0 {
		return nil, nil, ErrWaiting
	}
	addresses, e := iface.Addrs()
	if e != nil {
		return nil, nil, e
	}
	var local net.IP
	for _, addr := range addresses {
		own, subnet, err := net.ParseCIDR(addr.String())
		if err == nil && own.To4() != nil && subnet.Contains(ip) {
			local = own.To4()
			break
		}
	}
	if local == nil {
		return nil, nil, ErrWaiting
	}
	if !directRoute(ctx, iface, ip) {
		return nil, nil, ErrWaiting
	}
	return iface, local, nil
}
func (s *Store) homeRemote(ctx context.Context, p AutoPolicy) (*Remote, error) {
	u, e := url.Parse(p.HomeURL)
	if e != nil {
		return nil, e
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsPrivate() || ip.To4() == nil || p.Interface == "" {
		return nil, fmt.Errorf("家庭端点需要明确的私网 IPv4 和物理网卡名称")
	}
	iface, local, e := physicalRoute(ctx, p.Interface, ip)
	if e != nil {
		return nil, e
	}
	var ca []byte
	var dev, pin string
	e = s.db.QueryRowContext(ctx, "SELECT ca,device,pin FROM account JOIN service_identity ON account.id=service_identity.id WHERE account.id=1").Scan(&ca, &dev, &pin)
	if e != nil {
		return nil, e
	}
	tok, e := readSecret(dev)
	if e != nil {
		return nil, e
	}
	r, e := makeRemote(p.HomeURL, ca, tok)
	if e != nil {
		return nil, e
	}
	wire := r.client.Transport.(*commitTransport)
	t := wire.normal
	t.TLSClientConfig.VerifyConnection = func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return errors.New("家庭端点缺少证书")
		}
		sum := sha256.Sum256(state.PeerCertificates[0].RawSubjectPublicKeyInfo)
		if hex.EncodeToString(sum[:]) != pin {
			return errors.New("家庭端点与配对服务身份不符")
		}
		return nil
	}
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: local}, Timeout: 5 * time.Second, Control: interfaceControl(iface)}
	t.DialContext = d.DialContext
	r.client.Transport = checkedTransport{wire, func(ctx context.Context) error {
		found, addr, e := physicalRoute(ctx, p.Interface, ip)
		if e != nil {
			return e
		}
		if found.Index != iface.Index || !addr.Equal(local) {
			return ErrWaiting
		}
		return nil
	}}
	return r, nil
}

// meter reserves the request length and counts bytes delivered to the application.
// Its total allowance is reserved in SQLite before any request is sent; after a
// crash the conservative reservation remains charged for the full 24h window.
type meter struct {
	mu          sync.Mutex
	next        http.RoundTripper
	limit, used int64
}
type meteredBody struct {
	io.ReadCloser
	m *meter
}

func (b meteredBody) Read(p []byte) (int, error) {
	// Reserve only the bandwidth available to this reader. Return unused
	// credit after a short read; multiple active responses share one budget.
	b.m.mu.Lock()
	allowed := min(int64(len(p)), b.m.limit-b.m.used)
	b.m.used += allowed
	b.m.mu.Unlock()
	if allowed == 0 {
		return 0, ErrWaiting
	}
	n, err := b.ReadCloser.Read(p[:allowed])
	b.m.mu.Lock()
	b.m.used -= allowed - int64(n)
	b.m.mu.Unlock()
	return n, err
}
func (m *meter) RoundTrip(req *http.Request) (*http.Response, error) {
	m.mu.Lock()
	if req.ContentLength < 0 || req.ContentLength > m.limit-m.used {
		m.mu.Unlock()
		return nil, ErrWaiting
	}
	m.used += req.ContentLength
	m.mu.Unlock()
	resp, e := m.next.RoundTrip(req)
	if e != nil {
		return nil, e
	}
	m.mu.Lock()
	tooLarge := resp.ContentLength > m.limit-m.used
	m.mu.Unlock()
	if tooLarge {
		resp.Body.Close()
		return nil, ErrWaiting
	}
	resp.Body = meteredBody{resp.Body, m}
	return resp, nil
}
func (s *Store) estimate(ctx context.Context, v Snapshot, codex bool) (int64, error) {
	rows, e := s.db.QueryContext(ctx, `SELECT o.kind,o.digest,o.size FROM snapshot_objects o WHERE o.snapshot=? AND NOT EXISTS
 (SELECT 1 FROM snapshot_objects x JOIN snapshots p ON p.id=x.snapshot AND p.receipt IS NOT NULL
 WHERE x.snapshot=? AND x.kind=o.kind AND x.digest=o.digest)`, v.ID, v.Parent)
	if e != nil {
		return 0, e
	}
	defer rows.Close()
	// An upper bound includes two negotiation bodies and framing per object.
	large := map[string]bool{}
	estimate := int64(8 << 10)
	for rows.Next() {
		var k, d string
		var size int64
		if e = rows.Scan(&k, &d, &size); e != nil {
			return 0, e
		}
		if k == "file" {
			f, e := os.Open(s.objectPath(objectfmt.Ref{Kind: k, Digest: d}))
			if e != nil {
				return 0, e
			}
			var hdr [12]byte
			_, e = io.ReadFull(f, hdr[:])
			f.Close()
			// Paged non-root file objects have a different header.
			if e != nil {
				return 0, e
			}
			if string(hdr[:4]) == "KDF1" && binary.BigEndian.Uint64(hdr[4:]) > uint64(smallLimit) {
				if !codex || v.Parent == nil {
					return 0, ErrWaiting
				}
				large[d] = true
			}
		}
		if size < 1<<20 {
			estimate += (size + 2) / 3 * 4
		} else {
			estimate += size
		}
		estimate += 1024
		if estimate > smallLimit {
			return 0, ErrWaiting
		}
	}
	if e = rows.Err(); e != nil {
		return 0, e
	}
	if len(large) > 0 {
		// Release the query before fetching its published parent, even on stores
		// configured with a single database connection.
		if e = rows.Close(); e != nil {
			return 0, e
		}
		if e = s.verifyCodexAppends(ctx, v, large); e != nil {
			return 0, e
		}
	}
	return estimate, nil
}
func (s *Store) AutoSync(ctx context.Context, v Snapshot, p AutoPolicy) (*Receipt, error) {
	activity, lockErr := s.projectActivity(v.Unit)
	if lockErr != nil {
		return nil, lockErr
	}
	defer activity.Close()
	b, e := s.binding(ctx, v.Unit)
	if e != nil {
		return nil, e
	}
	if b.LocalFilesDeleted {
		return nil, ErrWaiting
	}
	if b.Profile == "codex" {
		lock, e := s.presetLock()
		if e != nil {
			return nil, e
		}
		defer lock.Close()
		state, e := s.CodexStatus(ctx)
		if e != nil {
			return nil, e
		}
		if !state.Enabled {
			return nil, ErrWaiting
		}
	}
	cfg, e := s.Schedule(ctx, v.Unit)
	if e != nil {
		return nil, e
	}
	if cfg.Policy == "manual" {
		return nil, ErrWaiting
	}
	if cfg.Policy == "home" {
		p.AwaySmall = false
	}
	receipt, _, err := s.withUpload(ctx, v.Unit, v.ID, func(current Snapshot, request string) (*Receipt, error) {
		return s.autoTransfer(ctx, current, request, p, b.Profile == "codex")
	})
	if errors.Is(err, errUploadActive) {
		return nil, ErrWaiting
	}
	if b.Profile == "codex" && !errors.Is(err, ErrWaiting) {
		s.recordPresetError(ctx, err)
	}
	return receipt, err
}
func (s *Store) autoTransfer(ctx context.Context, v Snapshot, request string, p AutoPolicy, codex bool) (*Receipt, error) {
	if p.HomeURL != "" {
		r, e := s.homeRemote(ctx, p)
		if e == nil {
			return s.sendSnapshot(ctx, r, v, request)
		}
		if !errors.Is(e, ErrWaiting) {
			return nil, e
		}
	}
	if !p.AwaySmall {
		return nil, ErrWaiting
	}
	estimate, e := s.estimate(ctx, v, codex)
	if e != nil {
		return nil, e
	}
	r, e := s.Remote(ctx)
	if e != nil {
		return nil, e
	}
	now := time.Now().Unix()
	key := newID()
	// A new task must fit in full. An interrupted one only needs the remaining
	// missing bodies, and a committed one needs just its idempotent receipt.
	// Reserve the remaining allowance atomically before asking the NAS.
	var allowance int64
	e = s.db.QueryRowContext(ctx, `WITH spent AS MATERIALIZED (
 SELECT (SELECT COALESCE(SUM(charged),0) FROM traffic WHERE snapshot=?1) AS task,
 (SELECT COALESCE(SUM(charged),0) FROM traffic WHERE at>?2) AS day
 ), budget AS (
 SELECT task,MIN(?3,?4-task,?5-day) AS amount FROM spent
 ) INSERT INTO traffic(id,snapshot,at,charged)
 SELECT ?6,?1,?7,amount FROM budget WHERE amount>0 AND (task>0 OR amount=?3)
 RETURNING charged`, v.ID, now-86400, estimate, smallLimit, dailyLimit, key, now).Scan(&allowance)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, ErrWaiting
	}
	if e != nil {
		return nil, e
	}
	m := &meter{next: r.client.Transport, limit: allowance}
	r.client.Transport = m
	ack, err := s.sendSnapshot(ctx, r, v, request)
	_, settleErr := s.db.ExecContext(context.Background(), "UPDATE traffic SET charged=? WHERE id=?", m.used, key)
	if err == nil {
		err = settleErr
	}
	return ack, err
}
