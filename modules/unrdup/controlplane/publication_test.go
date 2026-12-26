//go:build linux && (amd64 || arm64)

package unrdup_test

import (
	"context"
	"crypto/sha256"
	"math"
	"net/netip"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// budgetConfig gives each service a distinct VIP and stable budget identity.
func budgetConfig(identities ...byte) *pb.ConfigT {
	config := &unrdupconfig.Config{SourceV4: xnetip.MustParseNetwork4("203.0.113.2/32")}
	for _, identity := range identities {
		config.Services = append(config.Services, unrdupconfig.Service{
			Incarnation:       [32]byte{identity},
			ModuleIncarnation: [32]byte{8},
			VIP:               netip.AddrFrom4([4]byte{192, 0, 2, identity}),
			Peers:             []netip.Addr{netip.MustParseAddr("203.0.113.1")},
			Locals:            []netip.Addr{netip.MustParseAddr("203.0.113.2")},
			Ingress:           "port0",
			FanoutRate:        3,
			FanoutBurst:       4,
			Endpoints:         []unrdupconfig.Endpoint{{Port: 443, Proto: 17, VSIncarnation: [32]byte{9, identity}}},
		})
	}
	return pb.ConfigObject(config)
}

// publishBudgets installs two budgets and holds their generation through cleanup.
func publishBudgets(t *testing.T, wire bool, options ...cpconfig.UpdateOption) (*unrdup.UnrdupService, *agent.Agent, *layout.UnrdupModuleConfig) {
	t.Helper()
	return publishWithHistory(t, wire, nil, options...)
}

func publishWithHistory(t *testing.T, wire bool, ids map[[32]byte]unrdup.SavedBalance, options ...cpconfig.UpdateOption) (*unrdup.UnrdupService, *agent.Agent, *layout.UnrdupModuleConfig) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: 64 << 20,
		Modules:  []string{"unrdup"}, ObjectTypes: []string{"l3b_ownership"},
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "unrdup", 16<<20)
	require.NoError(t, err)
	options = append(options, cpconfig.WithDelivery(dataplane.Deliver))
	backend := unrdup.NewBackend(owner, options...)
	if ids != nil {
		backend.History = ids
	}
	service := unrdup.NewUnrdupService(backend)
	created, err := updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{Name: "reverse", Config: budgetConfig(1, 2)})
	require.NoError(t, err)
	if wire {
		dataplane.WireInput(t, owner, "port0", "test", []cpconfig.ChainModuleConfig{{Type: "unrdup", Name: "reverse"}})
	}
	generation, err := owner.Instance.Pin()
	require.NoError(t, err)
	t.Cleanup(generation.Release)
	record := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule("unrdup", "reverse")))
	require.NotNil(t, record)
	require.NotNil(t, generation.LookupObject("l3b_ownership", "reverse"))
	require.EqualValues(t, 1, record.CpModule.ObjectCount)
	require.Equal(t, created.Revision, record.Revision[:])
	require.EqualValues(t, 2, record.ServiceCount)
	require.NotNil(t, record.Services.Get())
	return service, owner, record
}

// Test_Unrdup_BudgetInterrupted models local state after interrupted transfer.
func Test_Unrdup_BudgetInterrupted(t *testing.T) {
	for _, state := range []string{"locked", "inactive"} {
		t.Run(state, func(t *testing.T) {
			service, owner, record := publishBudgets(t, false)
			generation := owner.Instance.Cp.CpConfigGen.Load()
			buckets := unsafe.Slice(record.Services.Get(), 2)
			second := &buckets[1]
			second.Credit = 113
			if state == "locked" {
				second.Locked = 1
			} else {
				second.Active = 0
			}
			defer func() { second.Locked, second.Active = 0, 1 }()
			locked, active, last := second.Locked, second.Active, second.LastMs
			request := &pb.UpdateConfigRequestT{Name: "reverse", ExpectedRevision: record.Revision[:], Config: budgetConfig(2, 1)}
			for range 2 {
				result, err := updateConfig(service, t.Context(), request)
				require.Equal(t, codes.Unavailable, status.Code(err))
				require.Nil(t, result)
				require.Same(t, generation, owner.Instance.Cp.CpConfigGen.Load())
				require.Zero(t, buckets[0].Locked)
				require.EqualValues(t, 1, buckets[0].Active)
				require.Equal(t, locked, second.Locked)
				require.Equal(t, active, second.Active)
				require.Equal(t, last, second.LastMs)
				require.EqualValues(t, 113, second.Credit)
			}
		})
	}
}

// Test_Unrdup_BudgetRollback verifies that refusal at a later bucket or install
// check preserves both reservation authorities and releases only acquired locks.
func Test_Unrdup_BudgetRollback(t *testing.T) {
	refused := status.Error(codes.Unavailable, "installation refused")
	var refuse bool
	service, owner, record := publishBudgets(t, false, cpconfig.WithInstallCheck(func() error {
		if refuse {
			return refused
		}
		return nil
	}))
	buckets := unsafe.Slice(record.Services.Get(), 2)
	first, second := &buckets[0], &buckets[1]
	first.Credit, second.Credit = 113, 1973
	firstTime, secondTime := first.LastMs, second.LastMs
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	current := owner.Instance.Cp.CpConfigGen.Load()
	revision := record.Revision
	request := &pb.UpdateConfigRequestT{Name: "reverse", Config: budgetConfig(2, 1), ExpectedRevision: revision[:]}
	request.Config.Services[0].FanoutRate = 11
	request.Config.Services[0].FanoutBurst = 1
	request.Config.Services[1].Endpoints[0].VsIncarnation[31] = 7
	for _, fault := range []string{"second locked", "second credit invalid", "second clock ahead", "install refused"} {
		t.Run(fault, func(t *testing.T) {
			defer func() {
				second.Locked, second.Credit, second.LastMs = 0, 1973, secondTime
				refuse = false
			}()
			switch fault {
			case "second locked":
				second.Locked = 1
			case "second credit invalid":
				second.Credit = 4001
			case "second clock ahead":
				second.LastMs = math.MaxUint64
			case "install refused":
				refuse = true
			}
			locked, credit, last := second.Locked, second.Credit, second.LastMs
			result, err := updateConfig(service, t.Context(), request)
			require.Equal(t, codes.Unavailable, status.Code(err))
			require.Nil(t, result)
			require.Same(t, current, owner.Instance.Cp.CpConfigGen.Load())
			require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
			require.Equal(t, revision, record.Revision)
			require.Zero(t, first.Locked)
			require.Equal(t, locked, second.Locked)
			require.EqualValues(t, 1, first.Active)
			require.EqualValues(t, 1, second.Active)
			require.EqualValues(t, 113, first.Credit)
			require.Equal(t, firstTime, first.LastMs)
			require.Equal(t, credit, second.Credit)
			require.Equal(t, last, second.LastMs)
		})
	}
	result, err := updateConfig(service, t.Context(), request)
	require.NoError(t, err)
	require.NotEqual(t, revision[:], result.Revision)
	generation, err := owner.Instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	next := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule("unrdup", "reverse")))
	require.NotNil(t, next)
	carried := unsafe.Slice(next.Services.Get(), next.ServiceCount)
	require.Len(t, carried, 2)
	require.Equal(t, second.Incarnation, carried[0].Incarnation)
	require.Equal(t, first.Incarnation, carried[1].Incarnation)
	require.Equal(t, carried[0].LastMs, carried[1].LastMs)
	require.GreaterOrEqual(t, carried[1].LastMs, firstTime)
	require.EqualValues(t, 1000, carried[0].Credit)
	require.Equal(t, min(uint64(4000), 113+3*(carried[1].LastMs-firstTime)), carried[1].Credit)
	for idx := range buckets {
		require.Zero(t, buckets[idx].Active)
		require.Zero(t, buckets[idx].Locked)
		require.EqualValues(t, 1, carried[idx].Active)
		require.Zero(t, carried[idx].Locked)
	}
}

// Test_Unrdup_ExactRetirement verifies that only removed identities may be
// retired and stale revisions cannot remove the surviving service.
func Test_Unrdup_ExactRetirement(t *testing.T) {
	service, _, record := publishBudgets(t, false)
	old := unsafe.Slice(record.Services.Get(), 2)
	revision := record.Revision
	request := &pb.UpdateConfigRequestT{Name: "reverse", Config: budgetConfig(2), ExpectedRevision: revision[:]}
	accepted, err := updateConfig(service, t.Context(), request)
	require.NoError(t, err)
	require.Zero(t, old[0].Active)
	require.Zero(t, old[1].Active)
	_, err = updateConfig(service, t.Context(), request)
	require.Equal(t, codes.Aborted, status.Code(err))
	remove := &pb.DeleteConfigRequestT{Name: "reverse", ExpectedRevision: revision[:]}
	_, err = deleteConfig(service, t.Context(), remove)
	require.Equal(t, codes.Aborted, status.Code(err))
	remove.ExpectedRevision = accepted.Revision
	_, err = deleteConfig(service, t.Context(), remove)
	require.NoError(t, err)
	_, err = showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: "reverse"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_Unrdup_RetiredIdentity verifies that reusing a retired identity cannot
// replenish a depleted budget in the same deployment.
func Test_Unrdup_RetiredIdentity(t *testing.T) {
	service, _, record := publishBudgets(t, false)
	first := record.Services.Get()
	first.Credit = 0
	removed, err := updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{
		Name:             "reverse",
		Config:           budgetConfig(2),
		ExpectedRevision: record.Revision[:],
	})
	require.NoError(t, err)
	restore := &pb.UpdateConfigRequestT{Name: "reverse", Config: budgetConfig(1, 2), ExpectedRevision: removed.Revision}
	_, err = updateConfig(service, t.Context(), restore)
	require.NoError(t, err)
	read, err := showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: "reverse"})
	require.NoError(t, err)
	budget := read.Observed.Budgets[0]
	require.True(t, budget.Available)
	require.Equal(t, min(uint64(4000), 3*(*budget.LastMs-first.LastMs)), *budget.CreditMilli)
	restore.ExpectedRevision = read.Revision
	restore.Config = budgetConfig(3, 2)
	_, err = updateConfig(service, t.Context(), restore)
	require.NoError(t, err)
}

// Test_Unrdup_BudgetObservation verifies that an unreadable balance has no
// numeric values and does not hide the accepted policy or healthy sibling.
func Test_Unrdup_BudgetObservation(t *testing.T) {
	service, owner, record := publishBudgets(t, true)
	buckets := unsafe.Slice(record.Services.Get(), 2)
	first := &buckets[0]
	first.Credit = 0
	request := &pb.ShowConfigRequestT{Name: "reverse"}
	baseline, err := showConfig(service, t.Context(), request)
	require.NoError(t, err)
	require.True(t, baseline.Observed.Adopted)
	require.Len(t, baseline.Observed.Budgets, 2)
	require.NotEmpty(t, baseline.Observed.Counters)
	for idx, budget := range baseline.Observed.Budgets {
		require.True(t, budget.Available)
		require.True(t, budget.FanoutReady)
		require.Equal(t, baseline.Config.Services[idx].Vip, budget.Vip)
		require.Equal(t, &buckets[idx].Credit, budget.CreditMilli)
		require.Equal(t, &buckets[idx].LastMs, budget.LastMs)
	}
	t.Run("pending worker", func(t *testing.T) {
		worker := owner.Instance.Dp.Workers.Get().Get()
		installed := worker.ConfigGenEctx.Load()
		worker.ConfigGenEctx.Store(nil)
		defer worker.ConfigGenEctx.Store(installed)
		response, err := showConfig(service, t.Context(), request)
		require.NoError(t, err)
		require.False(t, response.Observed.Adopted)
		require.Len(t, response.Observed.Budgets, 2)
		for _, budget := range response.Observed.Budgets {
			require.True(t, budget.Available)
			require.False(t, budget.FanoutReady)
		}
	})
	domain, err := l3bshm.ClockDomain()
	require.NoError(t, err)
	require.Equal(t, sha256.Sum256([]byte(domain)), record.ClockDomain)
	for _, fault := range []string{"busy", "inactive", "excess credit", "future timestamp", "wrong clock domain"} {
		t.Run(fault, func(t *testing.T) {
			last, domain := first.LastMs, record.ClockDomain
			defer func() {
				first.LastMs, record.ClockDomain = last, domain
				first.Locked, first.Active, first.Credit = 0, 1, 0
			}()
			switch fault {
			case "busy":
				first.Locked = 1
			case "inactive":
				first.Active = 0
			case "excess credit":
				first.Credit = 4001
			case "future timestamp":
				first.LastMs = math.MaxUint64
			case "wrong clock domain":
				record.ClockDomain[0] ^= 1
			}
			locked := first.Locked
			response, err := showConfig(service, t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, locked, first.Locked)
			require.Equal(t, baseline.Revision, response.Revision)
			require.Equal(t, baseline.Config, response.Config)
			require.Len(t, response.Observed.Budgets, 2)
			for idx, budget := range response.Observed.Budgets {
				if idx == 1 && fault != "wrong clock domain" {
					require.Equal(t, baseline.Observed.Budgets[idx], budget)
					continue
				}
				require.Equal(t, baseline.Config.Services[idx].Vip, budget.Vip)
				require.False(t, budget.Available)
				require.False(t, budget.FanoutReady)
				require.Nil(t, budget.CreditMilli)
				require.Nil(t, budget.LastMs)
			}
		})
	}
}

// Test_Unrdup_InconsistentProjection verifies that accepted policy cannot be
// reported as authoritative when its published representation disagrees.
func Test_Unrdup_InconsistentProjection(t *testing.T) {
	service, _, record := publishBudgets(t, true)
	bucket := record.Services.Get()
	endpoint := record.Endpoints4.Get()
	require.NotNil(t, endpoint)
	request := &pb.ShowConfigRequestT{Name: "reverse"}
	for _, fault := range []string{"revision", "export length", "short incarnation", "binding", "rate", "ingress", "peer count", "local count", "VS"} {
		t.Run(fault, func(t *testing.T) {
			revision, size, bound := record.Revision, record.ExportSize, record.Bound
			rate, ingress := bucket.FanoutRate, bucket.Ingress
			peers, locals, virtual := bucket.PeerCount, bucket.LocalCount, endpoint.UdpIncarnation
			defer func() {
				record.Revision, record.ExportSize, record.Bound = revision, size, bound
				bucket.FanoutRate, bucket.Ingress = rate, ingress
				bucket.PeerCount, bucket.LocalCount, endpoint.UdpIncarnation = peers, locals, virtual
			}()
			switch fault {
			case "revision":
				record.Revision = [32]byte{}
			case "export length":
				record.ExportSize = 0
			case "short incarnation":
				config := budgetConfig(1, 2)
				config.Services[0].ModuleIncarnation = config.Services[0].ModuleIncarnation[:31]
				data := fbtest.Receive(pb.NewUpdateConfigRequest("", config, nil)).Table().Bytes
				export := unsafe.Slice(record.AcceptedExport.Get(), size)
				require.LessOrEqual(t, len(data), len(export))
				defer copy(export, append([]byte(nil), export...))
				record.ExportSize = uint64(copy(export, data))
			case "binding":
				record.Bound = 0
			case "rate":
				bucket.FanoutRate++
			case "ingress":
				bucket.Ingress++
			case "peer count":
				bucket.PeerCount = 0
			case "local count":
				bucket.LocalCount = 0
			case "VS":
				endpoint.UdpIncarnation[31] ^= 1
			}
			response, err := showConfig(service, t.Context(), request)
			require.Equal(t, codes.DataLoss, status.Code(err))
			require.Nil(t, response)
		})
	}
	response, err := showConfig(service, t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, budgetConfig(1, 2), response.Config)
}

// Test_Unrdup_FirstLinkConflict verifies that a stale first link aborts
// and a fresh attempt reuses the winning object.
func Test_Unrdup_FirstLinkConflict(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: 64 << 20, Modules: []string{"unrdup"}, ObjectTypes: []string{l3bshm.OwnershipType},
		Devices: []string{"port0"}, DeviceTypes: []string{"plain"},
	})
	instance := dataplane.Instance()
	first, err := agent.Attach(instance, "first", 16<<20)
	require.NoError(t, err)
	second, err := agent.Attach(instance, "second", 16<<20)
	require.NoError(t, err)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	service := unrdup.NewUnrdupService(unrdup.NewBackend(second, delivery))
	request := &pb.UpdateConfigRequestT{Name: "second", Config: budgetConfig(2)}
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Keep the configuration lock until the second writer pins the old generation.
	var object *layout.CpObject
	started := false
	check := cpconfig.WithGenerationCheck(func(_, next *layout.CpConfigGen) error {
		object = (&zone.Generation{Gen: next}).LookupObject(l3bshm.OwnershipType, l3bshm.OwnershipName)
		started = true
		go func() {
			_, err := updateConfig(service, ctx, request)
			done <- err
		}()
		for atomic.LoadUint64(&second.Agent.LoadedEntityCount) == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			runtime.Gosched()
		}
		return nil
	})
	winner := unrdup.NewUnrdupService(unrdup.NewBackend(first, delivery, check))
	_, err = updateConfig(winner, ctx, &pb.UpdateConfigRequestT{Name: "first", Config: budgetConfig(1)})
	if err != nil && started {
		cancel()
		<-done
	}
	require.NoError(t, err)
	err = <-done
	require.Equal(t, codes.Aborted, status.Code(err), "%v", err)
	before, err := instance.Pin()
	require.NoError(t, err)
	defer before.Release()
	require.NotNil(t, object)
	require.Same(t, object, before.LookupObject(l3bshm.OwnershipType, l3bshm.OwnershipName))
	require.Nil(t, before.LookupModule("unrdup", "second"))
	_, err = updateConfig(service, ctx, request)
	require.NoError(t, err)
	after, err := instance.Pin()
	require.NoError(t, err)
	defer after.Release()
	require.Same(t, object, after.LookupObject(l3bshm.OwnershipType, l3bshm.OwnershipName))
	require.NotNil(t, after.LookupModule("unrdup", "second"))
}
