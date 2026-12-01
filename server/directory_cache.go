package server

import (
	"container/list"
	"sync"

	"kirius.local/kiriusdrive/internal/objectfmt"
)

const directoryCacheBytes = 24 << 20

type cachedDirectory struct {
	id    string
	index *objectfmt.DirectoryIndex
}

type directoryLoad struct {
	done  chan struct{}
	index *objectfmt.DirectoryIndex
	err   error
}

// Cache immutable metadata only. Authorization and snapshot visibility are
// checked against SQLite on every request, including cache hits.
type directoryCache struct {
	mu      sync.Mutex
	byID    map[string]*list.Element
	loading map[string]*directoryLoad
	recent  list.List
	bytes   int
}

func (s *Store) directory(id string) (*objectfmt.DirectoryIndex, error) {
	c := &s.directoryIndexes
	c.mu.Lock()
	if entry := c.byID[id]; entry != nil {
		c.recent.MoveToFront(entry)
		index := entry.Value.(cachedDirectory).index
		c.mu.Unlock()
		return index, nil
	}
	if pending := c.loading[id]; pending != nil {
		c.mu.Unlock()
		<-pending.done
		return pending.index, pending.err
	}
	if c.loading == nil {
		c.loading = make(map[string]*directoryLoad)
		c.byID = make(map[string]*list.Element)
	}
	pending := &directoryLoad{done: make(chan struct{})}
	c.loading[id] = pending
	c.mu.Unlock()

	index, err := objectfmt.IndexDirectory(id, s.readForFormat)
	c.mu.Lock()
	defer c.mu.Unlock()
	pending.index, pending.err = index, err
	delete(c.loading, id)
	close(pending.done)
	if err == nil && index.Weight() <= directoryCacheBytes {
		for c.bytes+index.Weight() > directoryCacheBytes {
			last := c.recent.Back()
			old := c.recent.Remove(last).(cachedDirectory)
			delete(c.byID, old.id)
			c.bytes -= old.index.Weight()
		}
		c.byID[id] = c.recent.PushFront(cachedDirectory{id, index})
		c.bytes += index.Weight()
	}
	return index, err
}
