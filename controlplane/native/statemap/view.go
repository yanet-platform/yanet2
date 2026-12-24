//go:build linux && (amd64 || arm64)

package statemap

import (
	"fmt"
	"sync"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Views owns the control plane's mappings for a table.
//
// Open each layer on its first cursor read. The caller keeps a layer
// alive for the entire read and drains readers before releasing it.
type Views struct {
	mu     sync.Mutex
	layers map[*layout.Fwmap]*mapping
}

// A mapping owns both virtual slices. Readers borrow only the view.
type mapping struct {
	Data         View
	Keys, Values *sdk.MappedVSlice[byte]
}

// View indexes one layer in the reading process's address space.
type View struct {
	layer        *layout.Fwmap
	keys, values []byte
}

// Open returns the view shared by all readers of the layer.
func (m *Views) Open(instance *zone.Instance, layer *layout.Fwmap) (*View, error) {
	if layer == nil {
		return nil, ErrInvalidConfig
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if view := m.layers[layer]; view != nil {
		return &view.Data, nil
	}
	keys, err := mapStore(instance, &layer.KeyStore, layer.IndexSize, layer.KeySize)
	if err != nil {
		return nil, fmt.Errorf("map keys: %w", err)
	}
	values, err := mapStore(instance, &layer.ValueStore, layer.IndexSize, layer.ValueSize)
	if err != nil {
		_ = keys.Close()
		return nil, fmt.Errorf("map values: %w", err)
	}
	view := &mapping{
		Keys: keys, Values: values,
		Data: View{layer: layer, keys: keys.Slice(), values: values.Slice()},
	}
	if m.layers == nil {
		m.layers = map[*layout.Fwmap]*mapping{}
	}
	m.layers[layer] = view
	return &view.Data, nil
}

// Release closes the views of a chain before its layers are freed.
func (m *Views) Release(head *layout.Fwmap) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for layer := head; layer != nil; layer = layer.Next.Get() {
		if view := m.layers[layer]; view != nil {
			_ = view.Keys.Close()
			_ = view.Values.Close()
			delete(m.layers, layer)
		}
	}
}

// mapStore leaves unlisted whole-record blocks in the original mapping.
func mapStore(instance *zone.Instance, store *layout.ShmVmapDesc, count uint32, width uint16) (*sdk.MappedVSlice[byte], error) {
	if width == 0 || store.Extents.IsNil() || store.ElemLen != uint64(count)*uint64(width) {
		return nil, ErrInvalidConfig
	}
	if store.Back.IsNil() {
		return &sdk.MappedVSlice[byte]{}, nil
	}
	return sdk.MapVSlice(instance, (*shm.VSlice[byte])(unsafe.Pointer(store)))
}

// Key returns the key at an index, or nil past the layer's capacity.
func (m *View) Key(idx uint32) unsafe.Pointer {
	if idx >= m.layer.IndexSize {
		return nil
	}
	return address(m.keys, &m.layer.KeyStore, m.layer.KeySize, idx)
}

// Value returns the value at an index, or nil past the layer's capacity.
func (m *View) Value(idx uint32) unsafe.Pointer {
	if idx >= m.layer.IndexSize {
		return nil
	}
	return address(m.values, &m.layer.ValueStore, m.layer.ValueSize, idx)
}

// address uses a flat byte offset except on stores without a mapping.
func address(view []byte, store *layout.ShmVmapDesc, width uint16, idx uint32) unsafe.Pointer {
	if view != nil {
		return unsafe.Pointer(&view[uintptr(idx)*uintptr(width)])
	}
	first := store.Extents.Get()
	perBlock := first.Bytes / uint32(width)
	blocks := unsafe.Slice(first, first.ExtentCount)
	return unsafe.Add(unsafe.Pointer(blocks[idx/perBlock].Block.Get()), uintptr(idx%perBlock)*uintptr(width))
}
