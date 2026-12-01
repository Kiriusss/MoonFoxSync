package server

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	stdhash "hash"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"kirius.local/kiriusdrive/internal/objectfmt"
)

// A proof connects the complete file digest to the ordered identities of the
// actual chunk files read for it. Manifests and every unit-scoped permission
// are checked on each publish. Holds and restores never consult this cache.
const maxPublishedProofs = 32768
const publishProofTTL = 6 * time.Hour

type publishedProof struct {
	id        string
	signature [32]byte
	expires   time.Time
}

type publishedProofs struct {
	deviceOnce sync.Once
	device     uint64
	supported  bool
	mu         sync.Mutex
	recent     list.List
	byFile     map[string]*list.Element
	reused     atomic.Uint64
}

func (p *publishedProofs) get(id string, now time.Time) (publishedProof, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.byFile[id]; e != nil {
		proof := e.Value.(publishedProof)
		if now.Before(proof.expires) {
			p.recent.MoveToFront(e)
			return proof, true
		}
		delete(p.byFile, id)
		p.recent.Remove(e)
	}
	return publishedProof{}, false
}

func (p *publishedProofs) put(proof publishedProof) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.byFile[proof.id]; e != nil {
		e.Value = proof
		p.recent.MoveToFront(e)
		return
	}
	if p.byFile == nil {
		p.byFile = make(map[string]*list.Element)
	}
	if len(p.byFile) == maxPublishedProofs {
		last := p.recent.Back()
		delete(p.byFile, p.recent.Remove(last).(publishedProof).id)
	}
	p.byFile[proof.id] = p.recent.PushFront(proof)
}

type chunkStamp struct {
	device, inode                        uint64
	size                                 int64
	ctimeSec, ctimeNS, mtimeSec, mtimeNS int64
}

func (st chunkStamp) appendTo(h stdhash.Hash) {
	var b [7 * 8]byte
	for i, n := range [...]uint64{st.device, st.inode, uint64(st.size), uint64(st.ctimeSec), uint64(st.ctimeNS), uint64(st.mtimeSec), uint64(st.mtimeNS)} {
		binary.LittleEndian.PutUint64(b[i*8:], n)
	}
	h.Write(b[:])
}

// Ignore coarse timestamps and the current clock second. A verification made
// inside the filesystem's current timestamp tick cannot certify a later edit
// in that same tick. Such new objects simply get the normal body check.
func (st chunkStamp) reliable(device uint64, before time.Time) bool {
	return st.device == device && st.inode != 0 && st.ctimeNS > 0 && st.ctimeSec > 0 && st.ctimeSec < before.Unix()
}

func (s *Store) verifyPublishedFile(id string, load objectfmt.Load, authorize func(objectfmt.Ref) error) error {
	info, err := objectfmt.ReadFile(id, load)
	if err != nil {
		return err
	}
	p := &s.publishedBodies
	p.deviceOnce.Do(func() { p.device, p.supported = proofDevice(filepath.Join(s.dir, "objects")) })
	if !p.supported || len(info.Chunks) == 0 {
		return objectfmt.VerifyFileContents(info, load)
	}
	now := time.Now()
	fingerprint := sha256.New()
	if proof, ok := p.get(id, now); ok {
		match := true
		for _, ref := range info.Chunks {
			if err := authorize(ref); err != nil {
				return err
			}
			if _, damaged := s.damagedObjects.Load(ref); damaged {
				match = false
				break
			}
			st, ok := proofStamp(s.path(ref), nil)
			if !ok || !st.reliable(p.device, now) {
				match = false
				break
			}
			st.appendTo(fingerprint)
		}
		if match && proof.signature == [32]byte(fingerprint.Sum(nil)) {
			p.reused.Add(1)
			return nil
		}
		fingerprint.Reset()
	}
	reliable := true
	err = objectfmt.VerifyFileContents(info, func(ref objectfmt.Ref) ([]byte, error) {
		if !reliable {
			return load(ref)
		}
		if err := authorize(ref); err != nil {
			return nil, err
		}
		data, st, ok, err := s.readChunkForProof(ref, p.device, now)
		reliable = ok
		if ok {
			st.appendTo(fingerprint)
		}
		return data, err
	})
	if err == nil && reliable {
		p.put(publishedProof{id, [32]byte(fingerprint.Sum(nil)), now.Add(publishProofTTL)})
	}
	return err
}

// The digest is checked by VerifyFileContents. The two identity observations
// bracket the read on the same open handle, even if the path is replaced.
func (s *Store) readChunkForProof(ref objectfmt.Ref, device uint64, now time.Time) ([]byte, chunkStamp, bool, error) {
	f, err := os.Open(s.path(ref))
	if errors.Is(err, os.ErrNotExist) {
		return nil, chunkStamp{}, false, &objectfmt.IntegrityError{Ref: ref}
	}
	if err != nil {
		return nil, chunkStamp{}, false, err
	}
	defer f.Close()
	before, ok := proofStamp("", f)
	if !ok || before.size < 0 || before.size > objectfmt.ChunkSize {
		data, err := io.ReadAll(io.LimitReader(f, objectfmt.ChunkSize+1))
		return data, chunkStamp{}, false, err
	}
	// One extra byte detects concurrent growth while keeping full-size
	// chunks to one allocation. The caller checks the precise length and digest.
	data := make([]byte, before.size+1)
	n, err := io.ReadFull(f, data)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, chunkStamp{}, false, err
	}
	if !before.reliable(device, now) {
		return data[:n], chunkStamp{}, false, nil
	}
	after, ok := proofStamp("", f)
	return data[:n], before, ok && before == after, nil
}
