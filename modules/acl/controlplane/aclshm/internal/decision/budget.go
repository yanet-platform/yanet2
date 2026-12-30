//go:build linux && (amd64 || arm64)

package decision

import (
	"fmt"
	"unsafe"
)

// Offsets count 32-bit words. Even a single level taking the whole
// 4 GiB budget would use at most 2^30 words.
const maxBuildBytes = 4 << 30

// The budget covers graph words, cache entries, group indices, complements,
// candidate lists and workspace proportional to the address domains.
// Input sets, fixed-size scratch buffers and allocator overhead are extra.
type buildBudget struct {
	limit     int
	remaining int
	temporary int
}

func (m Classes) buildBudget(alternatives int, limit uint64) (int, buildBudget, error) {
	limit = min(limit, maxBuildBytes)
	root := uint64(m[Device]) * uint64(m[Protocol]) * uint64(m[SourcePort])
	initialWords := root + uint64(alternatives)
	if initialWords > limit/uint64(wordBytes) {
		return 0, buildBudget{}, fmt.Errorf(
			"root of %d words and %d alternative indices exceed %d-byte graph build limit",
			root, alternatives, limit,
		)
	}
	remaining := limit - uint64(wordBytes)*initialWords
	workspace := m.addressWorkspaceBytes()
	if workspace > remaining {
		return 0, buildBudget{}, fmt.Errorf("address classes exceed %d-byte graph build limit", limit)
	}
	return int(root), buildBudget{limit: int(limit), remaining: int(remaining - workspace)}, nil
}

func (m *buildBudget) Reserve(size int) error {
	if size > m.remaining {
		return fmt.Errorf("decision graph exceeds %d-byte build limit", m.limit)
	}
	m.remaining -= size
	return nil
}

// ReserveTemporary charges retained lists and caches until compaction.
func (m *buildBudget) ReserveTemporary(size int) error {
	if err := m.Reserve(size); err != nil {
		return err
	}
	m.temporary += size
	return nil
}

func (m *buildBudget) Release(size int) {
	m.remaining += size
}

func (m *buildBudget) ReleaseTemporary() {
	m.remaining += m.temporary
	m.temporary = 0
}

// Each address page needs a buffer and a directory entry. Destination
// classes also index the candidate lists, including one end offset.
func (m Classes) addressWorkspaceBytes() uint64 {
	const indexBytes = uint64(unsafe.Sizeof(int(0)))
	pages := pageCount(m[Destination]) + pageCount(m[Source])
	pageBytes := uint64(pages) * uint64((pageSize+1)*wordBytes)
	offsetBytes := (uint64(m[Destination]) + 1) * indexBytes
	return pageBytes + offsetBytes
}
