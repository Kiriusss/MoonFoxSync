package engine

import (
	"bytes"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAwayRetryReadsLostPublishReceipt(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	var lost atomic.Bool
	var requests atomic.Int64
	handler := f.nas.Handler()
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if strings.HasSuffix(r.URL.Path, "/finalize") && lost.CompareAndSwap(false, true) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, r)
			if response.Code != http.StatusOK {
				t.Errorf("finalize returned %d", response.Code)
			}
			panic(http.ErrAbortHandler)
		}
		handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw})
	if _, err := f.s.db.Exec("UPDATE account SET url=?,ca=?", proxy.URL, ca); err != nil {
		t.Fatal(err)
	}
	makeFile(t, f.source, "sample.bin", strings.Repeat("a", 6<<20))
	v, err := f.s.Snapshot(ctx, f.unit, "")
	if err != nil {
		t.Fatal(err)
	}
	away := AutoPolicy{AwaySmall: true}
	if _, err = f.s.AutoSync(ctx, v, away); err == nil || !lost.Load() {
		t.Fatalf("expected lost receipt, got %v", err)
	}
	if _, err = f.s.db.Exec("UPDATE traffic SET at=?", time.Now().Add(-48*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	requests.Store(0)
	ack, err := f.s.AutoSync(ctx, v, away)
	if err != nil || ack.Snapshot != v.ID || requests.Load() != 1 {
		t.Fatalf("receipt %v, err %v, %d requests", ack, err, requests.Load())
	}
	var used int64
	if err = f.s.db.QueryRow("SELECT SUM(charged) FROM traffic WHERE snapshot=?", v.ID).Scan(&used); err != nil || used > smallLimit || used < 6<<20 {
		t.Fatal(used, err)
	}
}

func TestCodexAwayAcceptsOnlyPublishedPrefix(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	t.Setenv("CODEX_HOME", t.TempDir())
	cfg, err := f.s.EnableCodex(ctx, f.unit, "network", 1)
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("q\n"), 6500000)
	file := filepath.Join(cfg.Root, "history.jsonl")
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	initial, err := f.s.Snapshot(ctx, cfg.Unit, "")
	if err != nil {
		t.Fatal(err)
	}
	away := AutoPolicy{AwaySmall: true}
	if _, err = f.s.AutoSync(ctx, initial, away); !errors.Is(err, ErrWaiting) {
		t.Fatalf("new large log eligible: %v", err)
	}
	if _, err = f.s.Sync(ctx, cfg.Unit, initial.ID); err != nil {
		t.Fatal(err)
	}
	data = append(data, []byte("{\"add\":true}\n")...)
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	writeCodexFixture(t, cfg.Root, "sessions/2026/12/02/rollout-small.jsonl", "{\"a\":123}\n")
	snap, err := f.s.Snapshot(ctx, cfg.Unit, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.AutoSync(ctx, snap, away); err != nil {
		t.Fatalf("published prefix with short append: %v", err)
	}
	r, err := f.s.Remote(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "restored")
	if report, err := r.Restore(ctx, cfg.Unit, snap.ID, "", dest); err != nil || report.Files != 2 {
		t.Fatal(report, err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "history.jsonl")); err != nil || !bytes.Equal(b, data) {
		t.Fatal("append restoration", err)
	}
	// A large modification that happens to share all full chunks is not an append.
	data[len(data)-3] = 'x'
	data = append(data, 'x', '\n')
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	rewrite, err := f.s.Snapshot(ctx, cfg.Unit, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.AutoSync(ctx, rewrite, away); !errors.Is(err, ErrWaiting) {
		t.Fatalf("edited prefix was treated as append: %v", err)
	}
}
