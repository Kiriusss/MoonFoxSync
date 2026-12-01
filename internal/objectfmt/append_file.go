package objectfmt

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
)

// ExtendVerified builds the canonical manifest of a growing file using a
// previously validated manifest. It reads the old prefix once to verify its
// whole-file digest, reuses its complete chunk IDs, then chunks only the tail.
// A rewrite returns matched=false before store is called; the caller can then
// seek its frozen input back to the beginning for an ordinary capture.
func (b *FileBuilder) ExtendVerified(src io.Reader, previous FileInfo, store Store) (root string, matched bool, err error) {
	if previous.Size < ChunkSize || len(previous.Chunks) != int((previous.Size+ChunkSize-1)/ChunkSize) {
		return "", false, nil
	}
	if b.block == nil {
		b.block = make([]byte, ChunkSize)
	}
	complete := int(previous.Size / ChunkSize)
	sum := sha256.New()
	chunks := make([]string, 0, len(previous.Chunks)+1)
	for _, ref := range previous.Chunks[:complete] {
		if _, err := io.ReadFull(src, b.block); err != nil {
			return "", false, err
		}
		sum.Write(b.block)
		chunks = append(chunks, ref.Digest)
	}
	tail := int(previous.Size % ChunkSize)
	if _, err := io.ReadFull(src, b.block[:tail]); err != nil {
		return "", false, err
	}
	sum.Write(b.block[:tail])
	if hex.EncodeToString(sum.Sum(nil)) != previous.SHA256 {
		return "", false, nil
	}
	size := uint64(previous.Size)
	for {
		n, err := io.ReadFull(src, b.block[tail:])
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return "", true, err
		}
		if n+tail == 0 {
			break
		}
		if len(chunks) >= maxFileChunks {
			return "", true, invalid("file chunk limit exceeded")
		}
		ref, err := put("chunk", b.block[:tail+n], store)
		if err != nil {
			return "", true, err
		}
		chunks = append(chunks, ref)
		sum.Write(b.block[tail : tail+n])
		size += uint64(n)
		if tail+n < ChunkSize {
			break
		}
		tail = 0
	}
	root, err = storeFileRoot(size, sum.Sum(nil), chunks, store)
	return root, true, err
}
