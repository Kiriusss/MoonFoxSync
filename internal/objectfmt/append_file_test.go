package objectfmt

import (
	"bytes"
	"testing"
)

func TestVerifiedAppendReusesOnlyCompleteChunks(t *testing.T) {
	for _, tail := range []int{0, 91} {
		prefix := bytes.Repeat([]byte{'p'}, 2*ChunkSize+tail)
		final := append(bytes.Clone(prefix), bytes.Repeat([]byte{'n'}, ChunkSize+3)...)
		blobs := map[Ref][]byte{}
		store := func(r Ref, b []byte) error { blobs[r] = bytes.Clone(b); return nil }
		root, err := BuildFile(bytes.NewReader(prefix), store)
		if err != nil {
			t.Fatal(err)
		}
		previous, err := ReadFile(root, func(r Ref) ([]byte, error) { return blobs[r], nil })
		if err != nil {
			t.Fatal(err)
		}
		want, err := BuildFile(bytes.NewReader(final), store)
		if err != nil {
			t.Fatal(err)
		}
		var builder FileBuilder
		var emitted int
		record := func(ref Ref, b []byte) error {
			if ref.Kind == "chunk" {
				emitted++
			}
			return store(ref, b)
		}
		got, matched, err := builder.ExtendVerified(bytes.NewReader(final), previous, record)
		if err != nil || !matched || got != want || emitted != 2 {
			t.Fatalf("tail=%d %s matched=%v writes=%d err=%v", tail, got, matched, emitted, err)
		}
		final[ChunkSize/2] ^= 1
		_, matched, err = builder.ExtendVerified(bytes.NewReader(final), previous, record)
		if err != nil || matched || emitted != 2 {
			t.Fatalf("reused rewritten prefix: %v / %d / %v", matched, emitted, err)
		}
	}
}
