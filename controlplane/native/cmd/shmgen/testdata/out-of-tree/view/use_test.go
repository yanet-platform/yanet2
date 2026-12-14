package view_test

import (
	"encoding/json"
	"os"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"

	view "github.com/yanet-platform/yanet2/controlplane/native/cmd/shmgen/testdata/out-of-tree/view"
)

// Test_Config_BuildInPlace verifies that generated relative pointers and
// atomics can build a graph inside aligned backing storage.
func Test_Config_BuildInPlace(t *testing.T) {
	type Families = [2]shm.Slice[view.Route]
	storage := make([]byte, view.ConfigSize+view.ConfigAlign+unsafe.Sizeof(Families{})+3*view.RouteSize)
	base := unsafe.Pointer(unsafe.SliceData(storage))
	padding := -uintptr(base) & (view.ConfigAlign - 1)
	config := (*view.Config)(unsafe.Add(base, padding))
	families := (*Families)(unsafe.Add(unsafe.Pointer(config), view.ConfigSize))
	routes := unsafe.Slice((*view.Route)(unsafe.Add(unsafe.Pointer(families), unsafe.Sizeof(*families))), 3)
	routes[0].Port = 443
	routes[1].Port = 8443
	routes[2].Port = 9443
	families[1].Ptr.Set(&routes[2])
	families[1].Len = 1
	config.Fallbacks.Ptr.Set(families)
	config.Enabled = 1
	config.Generation.Store(7)
	config.Routes.Ptr.Set(&routes[0])
	config.Routes.Len = 2
	config.Action.Tag = view.ActionForwardTag
	config.Action.AsForward().Port = 443
	require.Equal(t, unsafe.Pointer(&config.Action), unsafe.Pointer(config.Action.AsForward()))

	require.Equal(t, uint64(7), config.Generation.Load())
	require.Equal(t, uint32(443), config.Routes.Ptr.Get().Port)
	require.Equal(t, uint64(2), config.Routes.Len)
	fallbacks := config.Fallbacks.Ptr.Get()
	require.Zero(t, fallbacks[0].Len)
	require.Equal(t, uint32(9443), fallbacks[1].Ptr.Get().Port)
	require.Nil(t, config.Action.AsDrop())
	require.Equal(t, uint32(443), config.Action.AsForward().Port)
}

// Test_Config_RustCompilerFacts verifies independently computed Rust
// sizes and offsets against the generated Go view.
func Test_Config_RustCompilerFacts(t *testing.T) {
	path := os.Getenv("RUST_LAYOUT_FACTS")
	if path == "" {
		t.Skip("set RUST_LAYOUT_FACTS to the layout target's --facts output")
	}
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	facts := map[string]uintptr{}
	require.NoError(t, json.Unmarshal(contents, &facts))
	got := map[string]uintptr{
		"size": unsafe.Sizeof(view.Config{}), "align": view.ConfigAlign,
		"enabled":    unsafe.Offsetof(view.Config{}.Enabled),
		"generation": unsafe.Offsetof(view.Config{}.Generation),
		"routes":     unsafe.Offsetof(view.Config{}.Routes), "route_size": unsafe.Sizeof(view.Route{}),
	}
	require.Equal(t, facts, got)
}
