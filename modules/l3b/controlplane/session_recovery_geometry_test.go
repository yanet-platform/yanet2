//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"math"
	"path/filepath"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3BModule_SessionRecoveryGeometry verifies that a restart preserves both
// worker positions and rejects inconsistent retained layers before takeover.
func Test_L3BModule_SessionRecoveryGeometry(t *testing.T) {
	for _, scenario := range []string{
		"valid front", "valid growth", "missing cursors", "table worker count",
		"front worker count", "back worker count", "all counts disagree with dataplane",
		"front key width", "back value width", "back size equals front", "back bucket mask",
		"front slot count differs from export", "third layer", "missing key store", "value stride", "bucket shift",
		"missing real array", "real index out of bounds", "duplicate real index", "reversed real index",
		"real identity differs from export", "real port presence differs from export", "real address differs from export",
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			directory := t.TempDir()
			t.Setenv(nativetest.KeepEnv, directory)
			dataplane := nativeDataplaneWorkers(t, 2)
			files, err := filepath.Glob(filepath.Join(directory, "*"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			instance := dataplane.Instance()
			delivery := cpconfig.WithDelivery(dataplane.Deliver)
			require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
			owner, err := agent.Attach(instance, "l3b", 16<<20)
			require.NoError(t, err)
			publisher := l3b.NewModulePublisher(owner, delivery)
			const name = "geometry"
			permit := func(kind pb.Kind) []byte {
				t.Helper()
				grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
				require.NoError(t, err)
				return grant.Permit
			}
			parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: permit(pb.Kind_KIND_SERVICE)})
			require.NoError(t, err)
			fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_WRR)
			service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
			require.NoError(t, err)
			service.Name = name
			service.Parent = &pb.ObjectRef{Name: name, Incarnation: parent.Accepted.Incarnation}
			service.MaxSessionSlots = new(uint32(1024))
			created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
				Vs: service, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE), InitialSessionSlots: new(uint32(64)),
			})
			require.NoError(t, err)
			if scenario != "valid front" {
				_, err = publisher.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequest{
					Name: name, ExpectedToken: created.Accepted.Token, NewSlots: new(uint32(128)),
				})
				require.NoError(t, err)
			}
			generation, err := instance.Pin()
			require.NoError(t, err)
			defer generation.Release()
			var table *layout.L3bSessionTableObject
			var descriptor *layout.VirtualService
			for _, entry := range generation.Objects() {
				if entry.Type == objectshm.SessionTableObjectType {
					table = (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
					object := generation.LookupObject(objectshm.VirtualServiceObjectType, entry.Name)
					require.NotNil(t, object)
					descriptor = &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(object)).VirtualService
				}
			}
			require.NotNil(t, table)
			require.EqualValues(t, 2, descriptor.RealServerCount)
			reals := unsafe.Slice(descriptor.RealServers.Get(), descriptor.RealServerCount)
			require.EqualValues(t, 2, table.WorkerCount)
			front := table.Table.Head.Load()
			require.NotNil(t, front)
			back := front.Next.Load()
			if scenario == "valid front" {
				require.Nil(t, back)
				require.EqualValues(t, 64, front.IndexSize)
			} else {
				require.NotNil(t, back)
				require.Nil(t, back.Next.Load())
				require.EqualValues(t, 64, back.IndexSize)
				require.EqualValues(t, 128, front.IndexSize)
			}
			positions := table.WorkerCursors.Get()
			require.NotNil(t, positions)
			cursors := unsafe.Slice(positions, 2)
			want := []uint64{1<<40 + 17, math.MaxUint64}
			copy(cursors, want)
			config := l3b.DefaultConfig()
			config.MemoryPath = xcfg.MustNonEmptyString(files[0])
			config.InstanceID = xcfg.NewRequired(uint32(0))
			config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
			before := instance.Agents()
			// No worker rounds or writes run while a single header is changed.
			module, attachErr := func() (*l3b.L3BModule, error) {
				original := [2]layout.RealServer(reals)
				defer copy(reals, original[:])
				switch scenario {
				case "missing real array":
					defer descriptor.RealServers.Set(&reals[0])
					descriptor.RealServers.Set(nil)
				case "real index out of bounds":
					reals[1].ByIncarnation = descriptor.RealServerCount
				case "duplicate real index":
					reals[1].ByIncarnation = reals[0].ByIncarnation
				case "reversed real index":
					reals[0].ByIncarnation, reals[1].ByIncarnation = reals[1].ByIncarnation, reals[0].ByIncarnation
				case "real identity differs from export":
					reals[0].Incarnation[31] ^= 1
				case "real port presence differs from export":
					reals[0].PortPresent ^= 1
				case "real address differs from export":
					(*layout.Net4Addr)(unsafe.Pointer(&reals[0].DestinationAddr)).Bytes[3] ^= 1
				case "missing cursors":
					defer table.WorkerCursors.Set(positions)
					table.WorkerCursors.Set(nil)
				case "table worker count":
					defer func() { table.WorkerCount = 2 }()
					table.WorkerCount = 1
				case "front worker count":
					defer func() { front.WorkerCount = 2 }()
					front.WorkerCount = 1
				case "back worker count":
					defer func() { back.WorkerCount = 2 }()
					back.WorkerCount = 1
				case "all counts disagree with dataplane":
					defer func() { table.WorkerCount, front.WorkerCount, back.WorkerCount = 2, 2, 2 }()
					table.WorkerCount, front.WorkerCount, back.WorkerCount = 1, 1, 1
				case "front key width":
					defer func() { front.KeySize++ }()
					front.KeySize--
				case "back value width":
					defer func() { back.ValueSize++ }()
					back.ValueSize--
				case "back size equals front":
					defer func() { back.IndexSize = 64 }()
					back.IndexSize = front.IndexSize
				case "back bucket mask":
					defer func() { back.IndexMask ^= 1 }()
					back.IndexMask ^= 1
				case "third layer":
					defer back.Next.Store(nil)
					back.Next.Store(front)
				case "missing key store":
					defer front.KeyStore.Set(front.KeyStore.Get())
					front.KeyStore.Set(nil)
				case "value stride":
					defer func() { front.ValuesInChunk++ }()
					front.ValuesInChunk--
				case "bucket shift":
					defer func() { back.BucketsChunkShift++ }()
					back.BucketsChunkShift--
				case "front slot count differs from export":
					defer func() { front.IndexSize = 128 }()
					front.IndexSize = 64
				}
				return l3b.NewL3BModule(config)
			}()
			if module != nil {
				defer func() { require.NoError(t, module.Close()) }()
			}
			require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
			require.Same(t, front, table.Table.Head.Load())
			require.Same(t, back, front.Next.Load())
			require.Same(t, positions, table.WorkerCursors.Get())
			require.Equal(t, want, cursors)
			if scenario == "valid front" || scenario == "valid growth" {
				require.NoError(t, attachErr)
				require.NotNil(t, module)
				require.EqualValues(t, 1, atomic.LoadUint32(&owner.Agent.Superseded))
				return
			}
			require.Zero(t, atomic.LoadUint32(&owner.Agent.Superseded), "invalid state displaced the incumbent: %v", attachErr)
			require.Equal(t, before, instance.Agents())
			require.Error(t, attachErr)
			require.Nil(t, module)
			_, err = publisher.GetService(ctx, &pb.GetServiceRequest{Name: name})
			require.NoError(t, err)
		})
	}
}
