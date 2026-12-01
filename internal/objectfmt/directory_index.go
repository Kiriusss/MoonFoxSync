package objectfmt

import "sort"

// DirectoryIndex describes the immutable leaves of a validated directory. A
// lookup or listing can seek directly to its page in existing snapshot formats.
type DirectoryIndex struct {
	leaves      []directoryLeaf
	size        int
	directories int
	weight      int
}

type directoryLeaf struct {
	entries           []Entry
	digest, lastName  string
	end, directoryEnd int // cumulative, exclusive
}

func IndexDirectory(id string, load Load) (*DirectoryIndex, error) {
	index := &DirectoryIndex{weight: 160}
	// Retain the first 2 MiB of decoded leaves. Larger directories
	// keep a compact page index and decode only requested leaves.
	const decodedBudget = 2 << 20
	decodedBytes := 0
	err := walkDirectory(id, load, func(digest string, entries []Entry) {
		pageBytes := 0
		lastName := ""
		for _, entry := range entries {
			if entry.Kind == "directory" {
				index.directories++
			}
			pageBytes += 112 + len(entry.Name) + len(entry.Digest) + len(entry.Target)
			lastName = entry.Name
		}
		index.size += len(entries)
		index.weight += 176 + len(lastName)
		page := directoryLeaf{digest: digest, lastName: lastName, end: index.size, directoryEnd: index.directories}
		if pageBytes <= decodedBudget-decodedBytes {
			page.entries = entries
			decodedBytes += pageBytes
			index.weight += pageBytes
		}
		index.leaves = append(index.leaves, page)
	})
	if err != nil {
		return nil, err
	}
	return index, nil
}

func (i *DirectoryIndex) Len() int { return i.size }

// Weight approximates the retained bytes, including names and object keys.
func (i *DirectoryIndex) Weight() int { return i.weight }

func (i *DirectoryIndex) entries(page int, load Load) ([]Entry, error) {
	if entries := i.leaves[page].entries; entries != nil {
		return entries, nil
	}
	return ReadDir(i.leaves[page].digest, load)
}

func (i *DirectoryIndex) Lookup(name string, load Load) (Entry, bool, error) {
	page := sort.Search(len(i.leaves), func(n int) bool { return i.leaves[n].lastName >= name })
	if page == len(i.leaves) {
		return Entry{}, false, nil
	}
	entries, err := i.entries(page, load)
	if err != nil {
		return Entry{}, false, err
	}
	pos := sort.Search(len(entries), func(n int) bool { return entries[n].Name >= name })
	if pos == len(entries) || entries[pos].Name != name {
		return Entry{}, false, nil
	}
	return entries[pos], true, nil
}

type entryGroup int

const (
	allEntries entryGroup = iota
	directoryEntries
	otherEntries
)

func (p directoryLeaf) count(group entryGroup) int {
	switch group {
	case directoryEntries:
		return p.directoryEnd
	case otherEntries:
		return p.end - p.directoryEnd
	default:
		return p.end
	}
}

// Page preserves the wire ordering: by raw name, optionally directories first
// with the original name order inside each group.
func (i *DirectoryIndex) Page(start, limit int, foldersFirst bool, load Load) ([]Entry, error) {
	if start < 0 || start > i.size || limit < 0 {
		return nil, invalid("invalid directory page")
	}
	out := make([]Entry, 0, min(limit, i.size-start))
	read := func(group entryGroup, offset, count int) error {
		page := sort.Search(len(i.leaves), func(n int) bool { return i.leaves[n].count(group) > offset })
		if page > 0 {
			offset -= i.leaves[page-1].count(group)
		}
		for ; page < len(i.leaves) && count > 0; page++ {
			if page > 0 && i.leaves[page].count(group) == i.leaves[page-1].count(group) {
				continue
			}
			entries, err := i.entries(page, load)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if group != allEntries && (entry.Kind == "directory") != (group == directoryEntries) {
					continue
				}
				if offset > 0 {
					offset--
					continue
				}
				out = append(out, entry)
				count--
				if count == 0 {
					break
				}
			}
		}
		return nil
	}
	if !foldersFirst {
		if err := read(allEntries, start, cap(out)); err != nil {
			return nil, err
		}
		return out, nil
	}
	if start < i.directories {
		if err := read(directoryEntries, start, min(limit, i.directories-start)); err != nil {
			return nil, err
		}
	}
	if err := read(otherEntries, max(0, start-i.directories), cap(out)-len(out)); err != nil {
		return nil, err
	}
	return out, nil
}
