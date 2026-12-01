package engine

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type interruptedRestore struct {
	next     http.RoundTripper
	mu       sync.Mutex
	block    bool
	requests map[string]int
}

func (w *interruptedRestore) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/content") {
		path := r.URL.Query().Get("path")
		w.mu.Lock()
		w.requests[path]++
		fail := w.block && path == "z.txt"
		w.mu.Unlock()
		if fail {
			return nil, errors.New("temporary disconnect")
		}
	}
	return w.next.RoundTrip(r)
}

func TestRestoreRetriesOnlyUnfinishedFiles(t *testing.T) {
	for _, tamper := range []bool{false, true} {
		name := "valid"
		if tamper {
			name = "damaged"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			for _, file := range []string{"a.txt", "z.txt"} {
				makeFile(t, f.source, file, "original "+file)
			}
			snap, err := f.s.Snapshot(ctx, f.unit, "resume")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.Sync(ctx, f.unit, snap.ID); err != nil {
				t.Fatal(err)
			}
			one := 1
			if _, err := f.s.SetTransferSettings(ctx, nil, &one); err != nil {
				t.Fatal(err)
			}
			r, err := f.s.Remote(ctx)
			if err != nil {
				t.Fatal(err)
			}
			w := &interruptedRestore{next: r.client.Transport, block: true, requests: map[string]int{}}
			r.client.Transport = w
			dst := filepath.Join(t.TempDir(), "restored")
			if _, err = r.Restore(ctx, f.unit, snap.ID, "", dst); err == nil {
				t.Fatal("expected interrupt")
			}
			if _, err = os.Lstat(dst); !os.IsNotExist(err) {
				t.Fatal("partial destination", err)
			}
			cache := r.partsFor(f.unit, snap.ID, "", dst).dir
			files, err := os.ReadDir(cache)
			if err != nil || len(files) != 1 {
				t.Fatal(files, err)
			}
			if tamper {
				if err := os.WriteFile(filepath.Join(cache, files[0].Name()), bytes.Repeat([]byte{'X'}, len("original a.txt")), 0600); err != nil {
					t.Fatal(err)
				}
			}
			w.block = false
			if _, err = r.Restore(ctx, f.unit, snap.ID, "", dst); err != nil {
				t.Fatal(err)
			}
			want := 1
			if tamper {
				want = 2
			}
			if w.requests["a.txt"] != want || w.requests["z.txt"] != 2 {
				t.Fatal(w.requests)
			}
			for _, file := range []string{"a.txt", "z.txt"} {
				body, err := os.ReadFile(filepath.Join(dst, file))
				if err != nil || string(body) != "original "+file {
					t.Fatal(file, err)
				}
			}
			if _, err = os.Stat(cache); !os.IsNotExist(err) {
				t.Fatal("stale cache after successful publication")
			}
		})
	}
}
