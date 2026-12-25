//go:build linux && (amd64 || arm64)

package l3bshm_test

import (
	"slices"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// moduleOwner attaches a native owner to a helper that knows all L3B object types.
func moduleOwner(t *testing.T) (*agent.Agent, *nativetest.Dataplane) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"l3b"}, ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"}, CPMemory: uint64(128 * datasize.MB)})
	owner, err := agent.Attach(dataplane.Instance(), "l3b", uint64(32*datasize.MB))
	require.NoError(t, err)
	return owner, dataplane
}

// Test_NewConfig_LinksAndEachAllocationFailure verifies that duplicate rules
// share links, counter IDs come from their services, and failed prefixes free.
func Test_NewConfig_LinksAndEachAllocationFailure(t *testing.T) {
	owner, dataplane := moduleOwner(t)
	table, err := objectshm.NewSessionTable(owner, "svc", 1, 16, 4)
	require.NoError(t, err)
	service, err := objectshm.NewVirtualService(owner, "svc", objectshm.VirtualServiceConfig{}, table)
	require.NoError(t, err)
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	require.NoError(t, cpconfig.UpdateObjects(owner.Instance, []*layout.CpObject{service.Object(), table.Object()}, options...))
	rules := []l3bshm.DestinationFilterRule{}
	for _, name := range []string{"svc", "svc", "missing"} {
		rules = append(rules, l3bshm.DestinationFilterRule{
			VirtualService: name,
			Net4s:          []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Net6s:          []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			ProtoRanges:    filter.ProtoRanges{{From: 17 << 8, To: 17<<8 | 255}},
		})
	}
	context := &owner.Agent.MemoryContext
	beforeBytes := context.BallocSize - context.BfreeSize
	beforeBlocks := context.BallocCount - context.BfreeCount
	beforeChild := context.FirstChild.Get()
	beforeHolds := owner.Agent.LoadedEntityCount
	nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
		module, err := l3bshm.NewConfig(owner, "test", rules)
		if err != nil {
			require.Nil(t, module)
		} else {
			config := (*layout.ModuleConfig)(unsafe.Pointer(module))
			require.EqualValues(t, 3, config.DestinationFilterRuleCount)
			require.EqualValues(t, 2, module.ObjectCount)
			require.Equal(t, []uint64{0, 0, 1}, unsafe.Slice(config.RuleObjectLinks.Get(), 3))
			counter := cpconfig.LookupCounter(&service.Object().LinkCounterRegistry, "packets")
			require.NotEqual(t, layout.CounterInvalid, counter)
			require.Equal(t, []uint64{counter, counter, layout.CounterInvalid}, unsafe.Slice(config.RuleLinkCounterIds.Get(), 3))
			require.NoError(t, l3bshm.Free(owner.Instance, module))
		}
		require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
		require.Equal(t, beforeBytes, context.BallocSize-context.BfreeSize)
		require.Equal(t, beforeBlocks, context.BallocCount-context.BfreeCount)
		require.Equal(t, beforeChild, context.FirstChild.Get())
		require.Equal(t, beforeHolds, owner.Agent.LoadedEntityCount)
		return err
	})
	module, err := l3bshm.NewConfig(owner, "published", rules[:2])
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{module}, options...))
	previous, err := owner.Instance.Pin()
	require.NoError(t, err)
	require.NoError(t, cpconfig.DeleteModule(owner.Instance, "l3b", "published", options...))
	require.ErrorIs(t, l3bshm.Free(owner.Instance, module), cpconfig.ErrStillReferenced)
	previous.Release()
	require.NoError(t, l3bshm.Free(owner.Instance, module))
	require.NoError(t, cpconfig.DeleteObject(owner.Instance, objectshm.VirtualServiceObjectType, "svc", options...))
	require.NoError(t, cpconfig.DeleteObject(owner.Instance, objectshm.SessionTableObjectType, "svc", options...))
	require.NoError(t, service.Free())
	require.NoError(t, table.Free())
}

// contextNames returns the names of a memory context's children, sorted.
func contextNames(context *layout.MemoryContext) []string {
	var out []string
	for child := context.FirstChild.Get(); child != nil; child = child.NextSibling.Get() {
		out = append(out, shm.String(child.Name[:]))
	}
	slices.Sort(out)
	return out
}

// Test_NewConfig_NamesMemoryContexts verifies that each address family holds
// its destination classifier in memory contexts of its own, named as the C
// build names them.
func Test_NewConfig_NamesMemoryContexts(t *testing.T) {
	owner, _ := moduleOwner(t)
	module, err := l3bshm.NewConfig(owner, "test", []l3bshm.DestinationFilterRule{{
		VirtualService: "missing",
		Net4s:          []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Net6s:          []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		ProtoRanges:    filter.ProtoRanges{{From: 17 << 8, To: 17<<8 | 255}},
	}})
	require.NoError(t, err)
	want := []string{
		"ip4:ipproto:line", "ip4:net4_dst:lpm", "ip4:root_joint:table", "ip4:rules",
		"ip6:ipproto:line", "ip6:net6_dst:hi", "ip6:net6_dst:lo", "ip6:root_joint:table", "ip6:rules",
	}
	slices.Sort(want)
	require.Equal(t, want, contextNames(&module.Entity.MemoryContext))
	require.NoError(t, l3bshm.Free(owner.Instance, module))
}
