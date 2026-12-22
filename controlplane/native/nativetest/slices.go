//go:build linux && (amd64 || arm64)

package nativetest

import (
	"syscall"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

// RequireModuleSliceChecks verifies that the dataplane checks every slice of
// a built module, which lists count of them, before it runs the module.
//
// While any one of the slices is longer than its extents hold, the update that
// runs the module is refused with EINVAL, naming the module. It passes once
// all have their lengths back. A failure names a slice by the offset of its
// descriptor in the module, which tells the field the commit hook leaves out.
//
// The module is not published yet, and the objects it links are. The
// dataplane knows the plain device type and the device port0, which the call
// leaves running the module.
func (m *Dataplane) RequireModuleSliceChecks(t testing.TB, owner *agent.Agent, module *layout.CpModule, count int) {
	t.Helper()
	deliver := cpconfig.WithDelivery(m.Deliver)
	item := cpconfig.PrepareError{Kind: "module", Type: shm.String(module.Type[:]), Name: shm.String(module.Name[:])}
	// The dataplane takes a module once a device runs it.
	require.NoError(t, cpconfig.UpdateModules(m.Instance(), []*layout.CpModule{module}, deliver))
	m.WireChain(t, "slices", "slices", []cpconfig.ChainModuleConfig{{Type: item.Type, Name: item.Name}})
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:  "port0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "slices", Weight: 1}},
	})
	require.NoError(t, err)
	update := func() error {
		return cpconfig.UpdateDevices(m.Instance(), []*layout.CpDevice{device}, deliver)
	}
	entity := &module.Entity
	var slices []*shm.VSlice[byte]
	for desc := entity.Vmaps.First.Get(); desc != nil; desc = desc.Next.Get() {
		slices = append(slices, (*shm.VSlice[byte])(unsafe.Pointer(desc)))
	}
	require.Len(t, slices, count, "the slices of the item")
	for _, slice := range slices {
		offset := uintptr(unsafe.Pointer(slice)) - uintptr(unsafe.Pointer(entity))
		var bytes uint64
		extents := slice.ExtentTable()
		for idx := range extents {
			bytes += uint64(extents[idx].Bytes)
		}
		// An element takes a byte at least, so the extents hold no more
		// elements than bytes.
		length := slice.ElemLen
		slice.ElemLen = bytes + 1
		err := update()
		slice.ElemLen = length

		var refusal *cpconfig.PrepareError
		require.ErrorAs(t, err, &refusal, "the slice at offset %d of the item", offset)
		item.Gen, item.Errno = refusal.Gen, syscall.EINVAL
		require.Equal(t, &item, refusal, "the slice at offset %d of the item", offset)
	}
	require.NoError(t, update(), "the item with its lengths back")
}
