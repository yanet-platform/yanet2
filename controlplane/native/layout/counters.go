//go:build linux && (amd64 || arm64)

package layout

import "unsafe"

// Counter returns the record at an index backed by an allocated name
// chunk, as counter_registry_get does.
func (m *CounterRegistry) Counter(index uint64) *Counter {
	chunks := unsafe.Slice(m.NameChunks.Get(), m.NameChunkCount)
	chunk := unsafe.Slice(chunks[index/CounterNameChunkLen].Get(), CounterNameChunkLen)
	return &chunk[index%CounterNameChunkLen]
}
